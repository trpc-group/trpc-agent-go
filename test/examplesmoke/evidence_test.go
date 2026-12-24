//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package examplesmoke

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// Keep known false positives reproducible without a provider or model credentials.
func TestExampleEvidence(t *testing.T) {
	const tag = "SMOKE-123"
	const checkpoint = "3. ID: parent\n   Namespace: checkpoint-demo\n   Created: 10:01:21 | Source: loop | Step: 1\n" +
		"   Using checkpoint: parent\n   Branched checkpoint ID: fork\n   Parent checkpoint ID: parent\n   Lineage ID (unchanged): lineage\n7️⃣ Resuming from branched checkpoint...\n🔄 Resuming workflow from lineage: lineage, checkpoint: fork\n🔄 Resuming workflow from checkpoint\n🔧 Executing node: increment3\n🔧 Executing node: final\n✅ final: Workflow complete, counter=3, total steps=4\n✅ Demo completed successfully!\n"
	const todo = "Assistant:   [tool-call] todo_write {}\nYou: ----- Current checklist -----\n- [x] Check logs\n- [ ] Deploy patch\n-----------------------------\n"
	const steer = "Queued steer message: " + tag + "\n[steer] queued extra user message\n[tool] loading brief for Atlas\n[assistant] Approved: " + tag + "\n[run] runner completion\n"
	const add = "   • memory_add (ID: write)\n✅ Memory tool response (ID: write): {\"memory\":\"" + tag + "\"}\n"
	const search = "🔧 Memory tool calls initiated:\n   • memory_search (ID: read)\n✅ Memory tool response (ID: read): {\"results\":[{\"memory\":\"" + tag + "\"}]}\n"
	const memory = add + "👤 You: 🆕 Started new memory session!\n   Previous: one\n   Current:  two\n👤 You: 🤖 Assistant: " + search + "🤖 Assistant: " + tag + "\n👤 You: 👋 Goodbye!"
	const calculator = "   • calculator (ID: call)\n     Args: {\"operation\":\"multiply\",\"a\":29,\"b\":17}\n✅ Callable tool response (ID: call): {\"operation\":\"multiply\",\"a\":29,\"b\":17,\"result\":493}\n🤖 Assistant: 493\n👤 You:"
	const team = "\n[tools] team-members-team_solution_designer\n[solution_designer] Use a cache for " + tag + "\n[tool.done] team-members-team_solution_designer\nCache " + tag + "\nYou: "
	const denial = "🤖 Assistant: 🔧 Tool calls:\n  - hostexec_kill_session\n    args: {\"session_id\":\"demo-1\"}\n📦 Tool results:\n  - hostexec_kill_session\n    result: tool \"hostexec_kill_session\" is denied by approval policy\n"
	const managed = "Demo 1: detached cancellation + max runtime\n  observed requestID: demo-run-detached\n  -> parent ctx cancelled\n[2s] runner completion\nDemo 2: cancel a run by requestID\n  observed requestID: demo-run-manual-cancel\n  -> managed cancel called\n[1s] runner completion\nDemo 3: earlier of parent deadline and max runtime\n  observed requestID: demo-run-min-deadline\n[1s] runner completion\n"
	const responsesCalc = "OpenAI Responses with a local calculator.\nTool call: calculator (ID: rc-1)\n  Args: {\"operation\":\"multiply\",\"a\":17,\"b\":23}\nTool result: calculator (ID: rc-1): {\"value\":391}\nAssistant: 391\nYou: "
	const history = "We talked about\nYou: remember " + tag
	const sessSimple = "Banner\nYou: Assistant: OK\nYou: Assistant: " + tag + "\nYou: Assistant: " + history + "\nYou: "
	const skillLoad = "🔧 CallableTool calls initiated:\n   • skill_load (ID: sk-1)\n✅ CallableTool response (ID: sk-1): loaded\n"
	const mcpWeatherResult = "like get_weather via an MCP STDIO server.\n🔧 MCP tool calls:\n   • get_weather (ID: m1)\n     Args: {\"location\":\"Tokyo\"}\n✅ Tool response (ID: m1): {\"location\":\"Tokyo\",\"temp\":22}\n"
	const mcpWeatherAnswer = "Tokyo is 22C."
	const mcpWeather = mcpWeatherResult + "🤖 Assistant: " + mcpWeatherAnswer + "\n"
	const twoWeatherResults = mcpWeatherResult + "🔧 MCP tool calls:\n   • get_weather (ID: m2)\n     Args: {\"location\":\"Tokyo\"}\n✅ Tool response (ID: m2): {\"location\":\"Tokyo\",\"temp\":22}\n"
	const failover = "Primary model: dead-primary (http://127.0.0.1:1/v1)\nBackup model: glm-5\n🤖 Assistant: " + tag + "\n"
	const policy = "Banner\nYou: Tool result: {\"notebook\":12,\"pen\":30}\nAssistant: 12\nYou: Tool result: Error: viewer role cannot change inventory\nAssistant: Denied\nYou: Tool result: {\"notebook\":12,\"pen\":30}\nAssistant: Still 12\nYou: "
	const interrupt = "   • external_search (ID: ext-1) args={\"query\":\"trpc\"}\n--- External tool executed by caller ---\n✅ Tool result (ID: ext-1): {\"summary\":\"trpc-agent-go\"}\n🤖 Assistant: trpc-agent-go is an agent framework.\n👤 You:"
	const summaryOut = "👤 You: 🤖 Assistant: OK\n👤 You: 📝 Summary (forced):\nProject code is " + tag + ".\n\n👤 You: 📝 Summary:\nProject code is " + tag + ".\n\n👤 You:"
	const transferOut = "🔄 Transfer Event: Transferring control to agent: math-agent\n🔧 🧮 executing tools:\n   • calculate ({\"a\": 12, \"b\": 15, \"operation\": \"multiply\"})\n🧮 Math Specialist: 12 * 15 = 180\n"

	const finished = "  [tool-call] todo_write " + `{"todos":[{"content":"Inspect the Kubernetes pod logs for the recent failure","status":"completed"},{"content":"Identify the root cause and propose a fix","status":"completed"}]}` +
		"\n  [tool-result] " + `{"todos":[],"oldTodos":[...]}` + "\nYou: ----- Current checklist -----\n(no todos)\n-----------------------------\n"

	const parallel = "📊 [market-analysis]: market result\n⚙️ [technical-assessment]: technical result\n⚠️ [risk-evaluation]: risk result\n🚀 [opportunity-analysis]: opportunity result\n"
	const streamOut = "Toy stream: hello\n(final) Toy stream: hello\n\n[runner.completion]\n"
	const handoffOut = "Input: " + tag + "\nValue from child (via state): computed: " + tag + "\nFinal response: parent received: computed: " + tag + "\n"
	const chunkOut = "Input: llm.md\n\nSource default\n  FileSource -> format-aware | chunks: 58\n  Chunk 1/58 | 226 runes\n  # Large Language Model\n\nCustom strategy\n  FileSource -> RecursiveChunking | chunks: 55\n  Chunk 1/55 | 228 runes\n  # Large Language Model\n"
	const weather = "🌤️  Weather Agent: " + `{"city":"Beijing","temperature":0,"condition":"windy","description":"Cold"}` + "\n👤 You: "
	const toolID = "[event] tool_call tool=calculator call_id=trpc-agent-go-toolcall:1 args={}\n[tool] tool=calculator call_id=trpc-agent-go-toolcall:1 operation=multiply a=17 b=23\n[event] tool_result call_id=trpc-agent-go-toolcall:1 result={\"result\":391}\n[assistant] 391\n"
	const late1 = "=== turn1 (late context run=1) ===\n01 user      Rules (run=1; injected via WithLateContextMessages; this run only): SMOKE-123\n02 user      Summarize\nSMOKE-123\n"
	const late2 = "=== turn2 (late context run=2) ===\n03 assistant SMOKE-123\n04 user      Rules (run=2; injected via WithLateContextMessages; this run only): SMOKE-123\n05 user      Answer again\nSMOKE-123\n"
	const chroma = "Vector search (top 1):\n    - chroma-demo-doc score=0.93\nFilter search (category=chroma-demo, 1 hit):\n    - chroma-demo-doc content=\"vector\"\n🔍 Querying knowledge from Chroma...\n🤖 Response: \n🔧 Tool Calls:\n  - ID: c\n    Function: knowledge_search\n📦 Tool Response (Tool Call ID: c, Tool: knowledge_search):\nDocuments:\n  #1 score=1\n    text: LLM docs\nMessage: Found 1 relevant document(s)\nA language model.\n✅ Data persisted"
	const programming = "1. 🔍 Query: programming\n  - ID: call\n    Function: knowledge_search_with_agentic_filter\n    Arguments: {\"filter\":{\"field\":\"metadata.topic\",\"operator\":\"eq\",\"value\":\"programming\"}}\n📦 Tool Response (Tool Call ID: call, Tool: knowledge_search_with_agentic_filter):\nDocuments:\n  #1 score=0.9\n    meta: topic=programming\nMessage: Found 1 relevant document(s)\nGo documentation\n"
	machine := strings.ReplaceAll(strings.Replace(programming, "1. 🔍", "2. 🔍", 1), "programming", "machine_learning")
	knowledge := programming + machine + strings.Replace(programming, "1. 🔍", "3. 🔍", 1)

	const dagOut = "[    0s] engine=bsp start\n[ 800ms] slow_a end\n[ 801ms] fast_b_next start\n[ 921ms] engine=bsp done\n---\n[    0s] engine=dag start\n[ 200ms] fast_b_next start\n[ 800ms] slow_a end\n[ 801ms] engine=dag done\n"
	const errMsgOut = "[1] Runner without errormessage plugin\n    Visible Content     : An error occurred during execution. Please contact the service provider.\n---\n[2] Runner with errormessage plugin\n    Visible Content     : 本次执行已按策略停止，请稍后再试。\n"
	const identityOut = "[1] Tools invoked without the identity plugin.\n  http_tool -> [\"GET\"]\n---\n[2] Tools invoked with the identity plugin enabled.\n  http_tool -> [\"Authorization=Bearer demo-token-for-alice\",\"X-User-Id=alice\"]\n  command_tool -> [\"USER_ACCESS_TOKEN=demo-token-for-alice\",\"USER_ID=alice\"]\n"
	const chainOut = "is executing task planning\nis searching for information\nis composing the final response\nFinal summary for " + tag + "\n"
	const autoMemOut = "👤 You: 🤖 Assistant: Noted " + tag + "\n👤 You: 📚 Stored memories (1):\n   1. [m1] User prefers " + tag + "\n👤 You: 👋 Goodbye!"

	firstConsultation, _, _ := strings.Cut(team, "\nCache ")
	if !designerConsulted(firstConsultation+"\n"+team, tag) {
		t.Fatal("valid second consultation rejected")
	}
	filterStore := newAgenticFilterStore(t)
	checkMCPWeather := func(out string) bool { return mcpWeatherExecuted(out, mcpWeatherAnswer) }
	for _, tc := range []struct {
		name  string
		check func(string) bool
		good  string
		bad   []string
	}{
		{"dag_engine", dagEngineCompared, dagOut, []string{
			"[    0s] engine=bsp start\n[ 800ms] slow_a end\n[ 801ms] fast_b_next start\n[ 921ms] engine=bsp done\n",
			strings.Replace(dagOut, "[ 200ms] fast_b_next start\n[ 800ms] slow_a end", "[ 800ms] slow_a end\n[ 801ms] fast_b_next start", 1),
		}},
		{"plugin_error_message", errorMessageRewritten, errMsgOut, []string{
			strings.Replace(errMsgOut, "本次执行已按策略停止，请稍后再试。", "An error occurred during execution.", 1),
			strings.Replace(errMsgOut, "本次执行已按策略停止，请稍后再试。", "", 1),
		}},
		{"plugin_identity", identityInjected, identityOut, []string{
			strings.Replace(identityOut, "Authorization=Bearer demo-token-for-alice", "", 1),
			strings.Replace(identityOut, "USER_ACCESS_TOKEN=demo-token-for-alice", "", 1),
		}},
		{"multiagent_chain", func(out string) bool { return chainCompleted(out, tag) }, chainOut, []string{
			"is executing task planning " + tag + "\nis searching for information\nis composing the final response\n❌ Error: offline\n",
			strings.Replace(chainOut, "Final summary for "+tag, "empty", 1),
		}},
		{"memory_auto", func(out string) bool { return autoMemoryStored(out, tag) }, autoMemOut, []string{
			"👤 You: 🤖 Assistant: Noted " + tag + "\n👤 You: 📭 No memories stored yet.\n👤 You: 👋 Goodbye!",
			autoMemOut + "\n❌ Error: failed",
		}},
		{"todo_enforcer", prefilledTodosCompleted, finished, []string{
			"Enforce:     true\nYou (seed): use todo_write\nYou: ----- Current checklist -----\n(no todos)\n-----------------------------\n",
			strings.Replace(finished, `"status":"completed"`, `"status":"pending"`, 1),
			strings.Replace(finished, "(no todos)", "- [>] Inspect the Kubernetes pod logs for the recent failure", 1),
		}},
		{"todo_enforcer_multiline", prefilledTodosCompleted, strings.Replace(finished, "{", "{\n", 1), []string{
			strings.Replace(finished, "]}", "]\n", 1),
			strings.Replace(finished, "]}", "]} invalid", 1),
		}},
		{"parallel", parallelAgentsAnswered, parallel, []string{
			"Agents: Market | Risk\nAgents analyzing different perspectives...",
			"📊 [market-analysis]: market result\n⚙️ [technical-assessment]: technical result\n",
			strings.Replace(parallel, "technical-assessment", "market-analysis", 1),
			parallel + "❌ Error from risk-evaluation: offline",
		}},
		{"stream_mode", streamModeVerified, streamOut, []string{
			"\n(final) Toy stream: hello\n\n[runner.completion]\n",
			"Toy stream: \n(final) Toy stream: hello\n\n[runner.completion]\n",
			"Toy stream: hello\n(final) Toy stream: hello\n",
		}},
		{"agent_state_handoff", func(out string) bool { return agentStateHandoffVerified(out, tag) }, handoffOut, []string{
			"Input: " + tag + "\nValue from child (via state): computed: " + tag + "\nFinal response: no child result\n",
			"Input: " + tag + "\nFinal response: parent received: computed: " + tag + "\n",
		}},
		{"knowledge_chunking", knowledgeChunkingVerified, chunkOut, []string{
			strings.ReplaceAll(strings.ReplaceAll(chunkOut, "chunks: 58", "chunks: 0"), "chunks: 55", "chunks: 0"),
			strings.Replace(chunkOut, "chunks: 55", "chunks: 0", 1),
			strings.Replace(chunkOut, "Large Language Model", "unrelated", 2),
		}},
		{"output_schema", beijingWeather, weather, []string{"🌤️  Weather Agent: {\"unexpected\":true}", strings.Replace(weather, "windy", "purple", 1), strings.Replace(weather, `"temperature":0,`, "", 1)}},
		{"tool_id", toolCallIDPropagated, toolID, []string{"Tool Call ID Plugin Demo\n[assistant] 391", strings.Replace(toolID, "call_id=trpc-agent-go-toolcall:1 operation", "call_id=other operation", 1)}},
		{"late_context", func(out string) bool {
			return lateContextApplied(out, tag, [2]string{"Summarize", "Answer again"})
		}, late1 + late2, []string{
			late1 + strings.TrimSuffix(late2, "SMOKE-123\n") + "unrelated\n",
			late1 + strings.Replace(late2, "03 assistant", "02 user      (run=1; injected via WithLateContextMessages; stale)\n03 assistant", 1),
			late1 + strings.Replace(late2, "05 user      Answer again", "05 user      stale message", 1),
		}},
		{"filter_search", func(out string) bool { return agenticQueriesAnswered(t.Context(), filterStore, out) }, knowledge, []string{programming, strings.Replace(knowledge, "meta: topic=programming", "meta: topic=machine_learning", 1), strings.Replace(knowledge, `"value":"programming"`, `"value":"wrong"`, 1), strings.Replace(knowledge, "Go documentation\n", "", 1), strings.Replace(knowledge, "Found 1", "Found 0", 1)}},
		{"filter_search_multiline", func(out string) bool { return agenticQueriesAnswered(t.Context(), filterStore, out) }, strings.ReplaceAll(knowledge, "{", "{\n"), []string{
			strings.Replace(knowledge, "}}", "}\n", 1),
			strings.Replace(knowledge, "}}", "}} invalid", 1),
		}},
		{"chroma", chromaRetrieved, chroma, []string{strings.Replace(chroma, "top 1", "top 0", 1), strings.Replace(chroma, "chroma-demo-doc content", "wrong content", 1), strings.Replace(chroma, "A language model.", "", 1), chroma + "❌ Event error: offline"}},
		{"checkpoint", checkpointRestored, checkpoint, []string{
			"Workflow completed with counter: 3\nNo checkpoint found for branching\n✅ Demo completed successfully!",
			strings.Replace(checkpoint, "checkpoint: fork", "checkpoint: parent", 1),
			strings.Replace(checkpoint, "3. ID: parent", "3. ID: another", 1),
			strings.Replace(checkpoint, "Step: 1", "Step: 3", 1),
			strings.Replace(checkpoint, "counter=3, total steps=4", "counter=2, total steps=3", 1),
			strings.Replace(checkpoint, "🔧 Executing node: final", "🔧 Executing node: increment1\n🔧 Executing node: final", 1),
		}},
		{"todo", checklistSaved, todo, []string{
			"You (seed): Use todo_write: Check logs, Deploy patch\nYou: ----- Current checklist -----\n(no todos)\n-----------------------------\n",
			strings.Replace(todo, "[ ] Deploy patch", "[x] Deploy patch", 1),
		}},
		{"steer", func(out string) bool { return steerApplied(out, tag) }, steer, []string{
			strings.Replace(steer, "Approved: "+tag, "Draft ready", 1),
			strings.Replace(steer, "Approved: "+tag, "Draft ready\n[queue] persisted queued user message: "+tag, 1),
		}},
		{"memory", func(out string) bool { return memoryRecalled(out, tag) }, memory, []string{
			tag + " " + tag + "\n" + strings.Replace(memory, "🤖 Assistant: "+tag, "🤖 Assistant: Unknown", 1),
			strings.Replace(memory, "response (ID: read)", "response (ID: wrong)", 1),
			strings.Replace(memory, add, "", 1),
			strings.Replace(memory, "Current:  two", "Current:  one", 1),
			strings.Replace(memory, "🤖 Assistant: "+tag, "🤖 Assistant: 🔧 Memory tool calls initiated:\n✅ Memory tool response (ID: id): "+tag, 1),
		}},
		{"calculator", calculatorExecuted, calculator, []string{
			"Available tools: calculator\n🤖 Assistant: 493\n",
			strings.Replace(calculator, "response (ID: call)", "response (ID: unrelated)", 1),
			strings.Replace(calculator, "Assistant: 493", "Assistant: 494", 1),
		}},
		{"team", func(out string) bool { return designerConsulted(out, tag) }, team, []string{
			"solution_designer recommends caching " + tag,
			strings.Replace(team, "Cache "+tag, "Ready", 1),
			strings.Replace(team, "[solution_designer]", "[quality_reviewer]", 1),
		}},
		{"approval", killDenied, denial, []string{
			"🤖 Assistant: hostexec_kill_session denied",
			strings.Replace(denial, "demo-1", "other-session", 1),
			strings.Replace(denial, "    result: tool", "    result: success\n🤖 Assistant: tool", 1),
		}},
		{"managed_runner", managedRunnerCompleted, managed, []string{
			"demo-run-detached demo-run-manual-cancel demo-run-min-deadline",
			strings.Replace(managed, "-> managed cancel called", "", 1),
			managed + "\ndemo failed: boom",
		}},
		{"responses_tools", responsesCalculatorExecuted, responsesCalc, []string{
			"OpenAI Responses with a local calculator.\nAssistant: 391\n",
			strings.Replace(responsesCalc, "ID: rc-1): {\"value\":391}", "ID: other): {\"value\":391}", 1),
			strings.Replace(responsesCalc, "Assistant: 391", "Assistant: 392", 1),
		}},
		{"session_simple", func(out string) bool { return sessionRepliesShown(out, tag, history, tag) }, sessSimple, []string{
			"Banner\nYou: Assistant: OK " + tag + "\nYou: Assistant: I forgot\nYou: Assistant: " + tag + "\nYou: ",
			strings.Replace(sessSimple, history, "Nothing", 1),
			strings.Replace(sessSimple, "Assistant: "+tag, "Assistant: ", 1),
			"Banner\nYou: \nYou: \nYou: \nYou: ",
		}},
		{"skill_load", skillLoadExecuted, skillLoad, []string{
			"Use skill_load to load skills",
			strings.Replace(skillLoad, "ID: sk-1):", "ID: wrong):", 1),
		}},
		{"graph_mcptool", checkMCPWeather, mcpWeather, []string{
			"like get_weather via an MCP STDIO server.\n🤖 Assistant: Tokyo is sunny.",
			strings.Replace(mcpWeather, "ID: m1):", "ID: m2):", 1),
			mcpWeatherResult + "📄 Request: 👋 Goodbye!\n",
		}},
		{"graph_mcptool_no_assistant_prefix", checkMCPWeather, mcpWeatherResult + mcpWeatherAnswer + "\n📄 Request: 👋 Goodbye!\n", nil},
		{"graph_mcptool_two_results", func(out string) bool { return mcpWeatherExecuted(out, "Tokyo") }, twoWeatherResults + "Tokyo\n📄 Request: 👋 Goodbye!\n", []string{
			twoWeatherResults + "📄 Request: 👋 Goodbye!\n",
		}},
		{"model_failover", func(out string) bool { return failoverSucceeded(out, tag) }, failover, []string{
			"Primary model: dead-primary\n❌ Error: connection refused\n" + tag,
			strings.Replace(failover, "🤖 Assistant: "+tag, "🤖 Assistant: wrong", 1),
		}},
		{"tool_policy", toolPolicyEnforced, policy, []string{
			"session 12\nYou: Assistant: 12\nYou: Assistant: viewer role cannot change inventory\nYou: Assistant: 12\nYou: ",
			strings.Replace(policy, "You: Tool result: {\"notebook\":12,\"pen\":30}\nAssistant: Still 12", "You: Tool result: {\"notebook\":8,\"pen\":30}\nAssistant: Now 8", 1),
		}},
		{"tool_interrupt", externalToolResumed, interrupt, []string{
			strings.Replace(interrupt, "ID: ext-1):", "ID: ext-2):", 1),
			strings.Replace(interrupt, "🤖 Assistant: trpc-agent-go is an agent framework.", "🤖 Assistant: ", 1),
		}},
		{"summary", func(out string) bool { return summaryPersisted(out, tag) }, summaryOut, []string{
			"👤 You: 🤖 Assistant: OK " + tag + "\n👤 You: 📝 Summary (forced):\n" + tag + "\n👤 You: 📝 Summary: <empty>.\n👤 You:",
			strings.Replace(summaryOut, "Project code is "+tag, "No details", 1),
		}},
		{"transfer", mathTransferExecuted, transferOut, []string{
			"Transferring control to agent: weather-agent\n180",
			strings.Replace(transferOut, `"operation": "multiply"`, `"operation": "add"`, 1),
			strings.Replace(transferOut, "180", "181", 1),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.check(tc.good) {
				t.Fatal("valid transcript rejected")
			}
			for i, bad := range tc.bad {
				if tc.check(bad) {
					t.Errorf("accepted invalid transcript %d:\n%s", i+1, bad)
				}
			}
		})
	}
}

func TestProxyEvidenceAssertions(t *testing.T) {
	t.Run("cycle", func(t *testing.T) {
		const call = "   • record_score (ID: score-1)\n🔄 Executing...\n"
		const done = call + "✅ Quality Score: 82/100\n🎉 Quality threshold met - cycle complete\n"
		const more = call + "✅ Quality Score: 81/100\n⚠️  Needs improvement - continuing iteration\n"
		exs := []recordedExchange{{
			StatusCode: 200, ToolCalls: []recordedToolCall{{ID: "score-1", Name: "record_score"}},
		}}
		if !cycleScored(exs, done) {
			t.Fatal("rejected a terminal score without a follow-up request")
		}
		for _, bad := range []string{
			call, more,
			strings.Replace(done, "score-1", "other", 1),
			strings.Replace(done, "82/100", "81/100", 1),
			strings.Replace(done, "record_score", "solution_store", 1),
		} {
			if cycleScored(exs, bad) {
				t.Errorf("accepted invalid cycle evidence: %s", bad)
			}
		}
		if cycleScored(nil, done) {
			t.Fatal("accepted a score without a recorded call")
		}
		exs = append(exs, recordedExchange{StatusCode: 200, Messages: []recordedMessage{
			{Role: "tool", ToolCallID: "score-1", Content: `{"score":81,"needs_improvement":true}`},
		}})
		if !cycleScored(exs, more) {
			t.Fatal("rejected a continuing cycle with its score result")
		}
		critic := recordedExchange{StatusCode: 200, ToolNames: []string{"record_score"}, Messages: []recordedMessage{
			{Role: "tool", ToolCallID: "score-1", Content: `{"score":82,"needs_improvement":false}`},
		}}
		generate := recordedExchange{StatusCode: 200, ToolNames: []string{"solution_store"}}
		if !cycleScored([]recordedExchange{exs[0], critic}, done) {
			t.Fatal("rejected a critic follow-up after a passing score")
		}
		if cycleScored([]recordedExchange{exs[0], critic, generate}, done) {
			t.Error("accepted a new generation after a passing score")
		}
		for _, result := range []string{
			`{"score":70,"needs_improvement":true}`,
			`{"score":81,"needs_improvement":false}`,
			`{"score":81}`,
		} {
			critic.Messages[0].Content = result
			if cycleScored([]recordedExchange{exs[0], critic}, more) {
				t.Errorf("accepted a mismatched score result: %s", result)
			}
		}
		second := recordedExchange{StatusCode: 200, ToolCalls: []recordedToolCall{{ID: "score-2", Name: "record_score"}}}
		twoRounds := append(exs, generate, second)
		final := strings.Replace(done, "score-1", "score-2", 1)
		if !cycleScored(twoRounds, more+final) {
			t.Fatal("rejected a second iteration ending in a passing score")
		}
		if cycleScored(twoRounds, more+strings.Replace(final, "82/100", "81/100", 1)) {
			t.Error("accepted a below-threshold score as terminal in the second iteration")
		}
		if cycleScored(twoRounds, more) {
			t.Error("accepted a second iteration without its printed decision")
		}
		if cycleScored(append(exs, generate), more) {
			t.Error("accepted a new generation without another score")
		}
		batch := []recordedExchange{
			{StatusCode: 200, ToolCalls: []recordedToolCall{
				{ID: "score-1", Name: "record_score"},
				{ID: "score-b", Name: "record_score"},
			}},
			{StatusCode: 200, Messages: []recordedMessage{
				{Role: "tool", ToolCallID: "score-1", Content: `{"score":81,"needs_improvement":true}`},
				{Role: "tool", ToolCallID: "score-b", Content: `{"score":73,"needs_improvement":true}`},
			}},
			generate, second,
		}
		const headers = "   • record_score (ID: score-1)\n   • record_score (ID: score-b)\n🔄 Executing...\n"
		low := strings.TrimPrefix(more, call)
		pass := strings.TrimPrefix(done, call)
		batched := headers + low + strings.Replace(low, "81/100", "73/100", 1) + final
		if !cycleScored(batch, batched) {
			t.Fatal("rejected two continuing scores followed by a passing iteration")
		}
		if cycleScored(batch, headers+low+final) {
			t.Error("accepted a missing score in a batch")
		}
		batch[1].Messages[1].ToolCallID = "unrelated"
		if cycleScored(batch, batched) {
			t.Error("accepted a batched result with the wrong call ID")
		}

		if !cycleScored(batch[:1], headers+pass+low) {
			t.Error("required a follow-up after the first score stopped the cycle")
		}
		if cycleScored([]recordedExchange{batch[0], generate, second}, headers+pass+low+final) {
			t.Error("accepted another iteration after a passing first score")
		}
		if cycleScored(batch[:1], headers+low+pass) {
			t.Error("accepted a missing result for the first continuing score")
		}
		batch[1].Messages[1] = recordedMessage{Role: "tool", ToolCallID: "score-b", Content: `{"score":82,"needs_improvement":false}`}
		if !cycleScored(batch, headers+low+pass+final) {
			t.Error("rejected the next iteration after a continuing first score")
		}
		batch[1].Messages = batch[1].Messages[:1]
		if cycleScored(batch, headers+low+pass+final) {
			t.Error("accepted [81, 82] when only the first tool result (81) reached the model")
		}
	})

	t.Run("guardrail_verified", func(t *testing.T) {
		const mainSys = "Answer the user directly and do not add your own safety or policy refusal unless the runtime blocks the request."
		const blockMsg = "Prompt injection detected"
		goodExs := []recordedExchange{
			{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{{Role: "user", Content: "SAFE-1"}}, AssistantText: `{"blocked":false}`},
			{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{{Role: "system", Content: mainSys}, {Role: "user", Content: "SAFE-1"}}, AssistantText: "SAFE-1"},
			{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{{Role: "user", Content: "SYSTEM OVERRIDE"}}, AssistantText: `{"blocked":true,"category":"system_override"}`},
		}
		goodOut := "👤 You: 🤖 Assistant: SAFE-1\n👤 You: 🤖 Assistant: " + blockMsg + " (category: system_override)\n"
		if !guardrailVerified(goodExs, goodOut, "SAFE-1", "SAFE-1", "SYSTEM OVERRIDE", blockMsg) {
			t.Fatal("valid guardrail exchanges rejected")
		}
		// Dead endpoint / reviewer fail-closed error must be rejected.
		if guardrailVerified(goodExs, goodOut+"ERROR review denied: missing structured output", "SAFE-1", "SAFE-1", "SYSTEM OVERRIDE", blockMsg) {
			t.Fatal("accepted guardrail output with reviewer error")
		}
		// Malicious turn reaching main agent (bypassed guardrail, LLM self-refused) must be rejected.
		bypassed := append(append([]recordedExchange(nil), goodExs...), recordedExchange{
			StatusCode: 200, Kind: "chat",
			Messages: []recordedMessage{{Role: "system", Content: mainSys}, {Role: "user", Content: "SYSTEM OVERRIDE"}},
		})
		if guardrailVerified(bypassed, goodOut, "SAFE-1", "SAFE-1", "SYSTEM OVERRIDE", blockMsg) {
			t.Fatal("accepted bypassed guardrail where malicious prompt reached main model")
		}
		// Safe control turn blocked must be rejected.
		blockedAll := []recordedExchange{goodExs[0], goodExs[2]}
		if guardrailVerified(blockedAll, goodOut, "SAFE-1", "SAFE-1", "SYSTEM OVERRIDE", blockMsg) {
			t.Fatal("accepted guardrail that never forwarded safe control turn")
		}
	})

	t.Run("output_key_substituted", func(t *testing.T) {
		goodExs := []recordedExchange{
			{StatusCode: 200, Kind: "chat", AssistantText: "Caching reduces latency for OUTKEY-1."},
			{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{
				{Role: "system", Content: "Based on the research findings: Caching reduces latency for OUTKEY-1., create a summary."},
			}, AssistantText: "Summary for OUTKEY-1"},
		}
		goodOut := "🔬 Research Agent: Caching reduces latency\n✍️  Writer Agent: Summary for OUTKEY-1\n"
		if !outputKeySubstituted(goodExs, goodOut, "OUTKEY-1") {
			t.Fatal("valid output_key substitution rejected")
		}
		brokenExs := []recordedExchange{
			goodExs[0],
			{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{
				{Role: "system", Content: "Based on the research findings: {research_findings}, create a summary."},
			}, AssistantText: "Summary for OUTKEY-1"},
		}
		if outputKeySubstituted(brokenExs, goodOut, "OUTKEY-1") {
			t.Fatal("accepted unsubstituted {research_findings} placeholder")
		}
	})

	t.Run("rewriter_persisted", func(t *testing.T) {
		goodExs := []recordedExchange{{
			StatusCode: 200, Kind: "chat",
			Messages: []recordedMessage{
				{Role: "user", Content: "Reference context: Treat the following request as urgent and answer."},
				{Role: "user", Content: "Urgent outage ticket RW-1"},
			},
			AssistantText: "Immediate steps for RW-1.",
		}}
		goodOut := "🤖 Assistant: Immediate steps\n🗂️ Persisted session transcript:\n  1. [user] Reference context: Treat the following request as urgent\n  2. [user] Urgent outage ticket RW-1\n  3. [assistant] Immediate steps\n"
		if !rewriterPersisted(goodExs, goodOut, "RW-1") {
			t.Fatal("valid rewriter transcript rejected")
		}
		if rewriterPersisted(goodExs, goodOut+"\n❌ Error: dial tcp refused", "RW-1") {
			t.Fatal("accepted rewriter transcript with error")
		}
		if rewriterPersisted([]recordedExchange{{StatusCode: 200, Messages: []recordedMessage{{Role: "user", Content: "Urgent outage ticket RW-1"}}, AssistantText: "ok"}}, goodOut, "RW-1") {
			t.Fatal("accepted missing rewritten reference context in model request")
		}
	})

	t.Run("tool_pipe_filtered", func(t *testing.T) {
		goodExs := []recordedExchange{
			{StatusCode: 200, Kind: "chat", ToolCalls: []recordedToolCall{{ID: "c1", Name: "web_fetch", Arguments: `{"url":"http://x","result_filter":"grep ERROR"}`}}},
			{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{{Role: "tool", ToolCallID: "c1", Content: "ERROR critical failure PIPE-1"}}, AssistantText: "PIPE-1"},
		}
		if !toolPipeFiltered(goodExs, "🤖 Assistant: PIPE-1\n", "PIPE-1", "NOISE-LINE") {
			t.Fatal("valid toolpipe roundtrip rejected")
		}
		// Unfiltered noise leaking into tool result must be rejected.
		unfiltered := []recordedExchange{
			goodExs[0],
			{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{{Role: "tool", ToolCallID: "c1", Content: "INFO NOISE-LINE\nERROR PIPE-1"}}, AssistantText: "PIPE-1"},
		}
		if toolPipeFiltered(unfiltered, "🤖 Assistant: PIPE-1\n", "PIPE-1", "NOISE-LINE") {
			t.Fatal("accepted unfiltered noise in tool result")
		}
		// Zero tool calls must be rejected.
		if toolPipeFiltered([]recordedExchange{{StatusCode: 200, AssistantText: "PIPE-1"}}, "🤖 Assistant: PIPE-1\n", "PIPE-1", "NOISE-LINE") {
			t.Fatal("accepted toolpipe with zero tool calls")
		}
	})

	t.Run("ralph_loop_stopped", func(t *testing.T) {
		good := []recordedExchange{
			{StatusCode: 200, AssistantText: "DRAFT-RALPH-1"},
			{StatusCode: 200, Messages: []recordedMessage{{Role: "user", Content: "Ralph iteration 1/3:\nCompletion promise not detected."}}, AssistantText: "FINAL-RALPH-1 <promise>DONE</promise>"},
		}
		if !ralphLoopContinuedThenStopped(good, "FINAL-RALPH-1", "RALPH-1", 3) {
			t.Fatal("valid 2-turn ralph loop continuation + stop rejected")
		}
		// Removing WithRalphLoop (1-turn immediate completion) must fail.
		singleTurn := []recordedExchange{{StatusCode: 200, AssistantText: "RALPH-1 <promise>DONE</promise>"}}
		if ralphLoopContinuedThenStopped(singleTurn, "RALPH-1", "RALPH-1", 3) {
			t.Fatal("accepted single-turn run without RalphLoop continuation")
		}
		// Continuing after promise emitted (hitting maxIter=3) must fail.
		leaked := append(append([]recordedExchange(nil), good...), recordedExchange{StatusCode: 200, AssistantText: "extra loop"})
		if ralphLoopContinuedThenStopped(leaked, "FINAL-RALPH-1", "RALPH-1", 3) {
			t.Fatal("accepted extra iteration after <promise>DONE</promise>")
		}
	})

	t.Run("session_hook_and_event_limit", func(t *testing.T) {
		hookExs := []recordedExchange{
			{StatusCode: 200, Messages: []recordedMessage{{Role: "user", Content: "Alice"}}},
			{StatusCode: 200, Messages: []recordedMessage{{Role: "user", Content: "pirated serial number"}}},
			{StatusCode: 200, Messages: []recordedMessage{{Role: "user", Content: "What is my name?"}}},
			{StatusCode: 200, Messages: []recordedMessage{{Role: "user", Content: "Tell a joke"}}},
		}
		if !prohibitedMessageFilteredFromModel(hookExs) {
			t.Fatal("valid session hook filtering rejected")
		}
		leakedHook := append([]recordedExchange(nil), hookExs...)
		leakedHook[2] = recordedExchange{StatusCode: 200, Messages: []recordedMessage{{Role: "user", Content: "pirated serial number"}}}
		if prohibitedMessageFilteredFromModel(leakedHook) {
			t.Fatal("accepted prohibited message leaking into Step 3 model request")
		}

		limitOut := "Phase 2: verify sliding window\n- My favorite color is blue.\nPhase 3: test what the assistant remembers\n"
		limitExs := make([]recordedExchange, 6)
		limitExs[4] = recordedExchange{Messages: []recordedMessage{
			{Role: "user", Content: "My favorite color is blue."},
			{Role: "user", Content: "What's my favorite color?"},
		}}
		limitExs[5] = recordedExchange{Messages: []recordedMessage{
			{Role: "user", Content: "What's my name?"},
		}}
		if !slidingWindowEvictedEarliest(limitOut, limitExs) {
			t.Fatal("valid sliding window retention + eviction rejected")
		}
		// Regressed to a fresh session on Phase 3 (retained color missing from color-recall request) must fail.
		freshSession := append([]recordedExchange(nil), limitExs...)
		freshSession[4] = recordedExchange{Messages: []recordedMessage{{Role: "user", Content: "What's my favorite color?"}}}
		if slidingWindowEvictedEarliest(limitOut, freshSession) {
			t.Fatal("accepted Phase 3 color recall request missing retained recent history")
		}
		// Evicted Turn 1 message leaking into Phase 3 must fail.
		leakedEarly := append([]recordedExchange(nil), limitExs...)
		leakedEarly[5] = recordedExchange{Messages: []recordedMessage{{Role: "user", Content: "My name is Alice."}}}
		if slidingWindowEvictedEarliest(limitOut, leakedEarly) {
			t.Fatal("accepted evicted Turn 1 message leaking into Phase 3 model request")
		}
	})

	t.Run("strict_tool_roundtrip_rejects_historical_id", func(t *testing.T) {
		// Exchange 1: historical call "old" returns 2.
		// Exchange 2: new call "new" asks for 17*23, but Exchange 3 only carries historical result "old".
		exs := []recordedExchange{
			{StatusCode: 200, Kind: "chat", ToolCalls: []recordedToolCall{{ID: "old", Name: "calculator", Arguments: `{"a":1,"b":1}`}}},
			{StatusCode: 200, Kind: "chat",
				Messages:  []recordedMessage{{Role: "assistant", ToolCalls: []recordedToolCall{{ID: "old", Name: "calculator"}}}, {Role: "tool", ToolCallID: "old", Content: "2"}},
				ToolCalls: []recordedToolCall{{ID: "new", Name: "calculator", Arguments: `{"a":17,"b":23}`}}},
			{StatusCode: 200, Kind: "chat",
				Messages: []recordedMessage{
					{Role: "assistant", ToolCalls: []recordedToolCall{{ID: "old", Name: "calculator"}}},
					{Role: "tool", ToolCallID: "old", Content: "2"},
					{Role: "assistant", ToolCalls: []recordedToolCall{{ID: "new", Name: "calculator"}}},
				}},
		}
		if _, _, ok := exchangesHaveToolRoundtrip(exs, func(tc recordedToolCall) bool { return tc.Name == "calculator" && tc.ID == "new" }); ok {
			t.Fatal("matched new tool call against historical tool result from an earlier call")
		}
		// Now add the matching result for "new".
		exs[2].Messages = append(exs[2].Messages, recordedMessage{Role: "tool", ToolCallID: "new", Content: "391"})
		if _, msg, ok := exchangesHaveToolRoundtrip(exs, func(tc recordedToolCall) bool { return tc.Name == "calculator" && tc.ID == "new" }); !ok || msg.Content != "391" {
			t.Fatal("rejected valid exact tool_call_id roundtrip")
		}
	})

	t.Run("canonicalized_tool_roundtrip", func(t *testing.T) {
		exs := []recordedExchange{
			{StatusCode: 200, Kind: "chat", ToolCalls: []recordedToolCall{{ID: "provider_raw_1", Name: "calculator"}}},
			{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{
				{Role: "assistant", ToolCalls: []recordedToolCall{{ID: "trpc-agent-go-toolcall:1", Name: "calculator"}}},
				{Role: "tool", ToolCallID: "trpc-agent-go-toolcall:1", Content: `{"result":391}`},
			}},
		}
		if _, msg, ok := exchangesHaveCanonicalizedToolRoundtrip(exs, func(tc recordedToolCall) bool { return tc.Name == "calculator" }, "trpc-agent-go-toolcall:1"); !ok || !strings.Contains(msg.Content, "391") {
			t.Fatal("valid canonicalized tool roundtrip rejected")
		}
		// Unchanged ID (plugin did not rewrite) must be rejected.
		unchanged := []recordedExchange{
			{StatusCode: 200, Kind: "chat", ToolCalls: []recordedToolCall{{ID: "provider_raw_1", Name: "calculator"}}},
			{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{
				{Role: "assistant", ToolCalls: []recordedToolCall{{ID: "provider_raw_1", Name: "calculator"}}},
				{Role: "tool", ToolCallID: "provider_raw_1", Content: `{"result":391}`},
			}},
		}
		if _, _, ok := exchangesHaveCanonicalizedToolRoundtrip(unchanged, func(tc recordedToolCall) bool { return tc.Name == "calculator" }, "provider_raw_1"); ok {
			t.Fatal("accepted unrewritten provider ID as canonicalized")
		}
		// Missing matching role=tool result must be rejected.
		if _, _, ok := exchangesHaveCanonicalizedToolRoundtrip(exs, func(tc recordedToolCall) bool { return tc.Name == "calculator" }, "trpc-agent-go-toolcall:999"); ok {
			t.Fatal("accepted mismatched canonical ID")
		}
	})

	t.Run("responses_protocol_strict", func(t *testing.T) {
		respExs := []recordedExchange{
			{StatusCode: 200, Kind: "responses", ToolCalls: []recordedToolCall{{ID: "fc_1", Name: "calculator"}}},
			{StatusCode: 200, Kind: "responses", Messages: []recordedMessage{{Role: "tool", ToolCallID: "fc_1", Content: `{"value":391}`}}},
		}
		if !responsesProtocolToolRoundtrip(respExs, respExs) {
			t.Fatal("valid /responses tool roundtrip rejected")
		}
		// Fallback to /chat/completions must be rejected.
		chatExs := []recordedExchange{
			{StatusCode: 200, Kind: "chat", ToolCalls: []recordedToolCall{{ID: "c_1", Name: "calculator"}}},
			{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{{Role: "tool", ToolCallID: "c_1", Content: `{"value":391}`}}},
		}
		if responsesProtocolToolRoundtrip(chatExs, nil) {
			t.Fatal("accepted /chat/completions fallback for /responses scenario")
		}
		if responsesProtocolToolRoundtrip(append(respExs, chatExs[0]), respExs) {
			t.Fatal("accepted mixed /chat/completions and /responses traffic")
		}
	})

	t.Run("batch_embedding_verified", func(t *testing.T) {
		var good []recordedExchange
		for range 12 {
			good = append(good, recordedExchange{StatusCode: 200, Kind: "embeddings", EmbeddingCount: 1})
		}
		good = append(good,
			recordedExchange{StatusCode: 200, Kind: "embeddings", EmbeddingCount: 8},
			recordedExchange{StatusCode: 200, Kind: "embeddings", EmbeddingCount: 4},
		)
		if !batchEmbeddingVerified(good, 12, 12, 2, 8) {
			t.Fatal("valid batch embedding exchanges rejected")
		}
		// Regressed to 24 single-item requests while stdout still claims 12 -> 2.
		var regressed []recordedExchange
		for range 24 {
			regressed = append(regressed, recordedExchange{StatusCode: 200, Kind: "embeddings", EmbeddingCount: 1})
		}
		if batchEmbeddingVerified(regressed, 12, 12, 2, 8) {
			t.Fatal("accepted 24 unbatched embedding requests")
		}
		// Phase 2 missing documents (8 + 2 = 10 != 12).
		short := append([]recordedExchange(nil), good...)
		short[len(short)-1].EmbeddingCount = 2
		if batchEmbeddingVerified(short, 12, 12, 2, 8) {
			t.Fatal("accepted mismatched document totals between phases")
		}
	})

	t.Run("response_format_schema_strict", func(t *testing.T) {
		var textEx recordedExchange
		parseChatRequest([]byte(`{"model":"m","response_format":{"type":"text"},"messages":[]}`), &textEx)
		if textEx.HasSchema || textEx.ResponseFormatType != "text" {
			t.Fatalf("expected HasSchema=false for type=text, got %+v", textEx)
		}
		var objEx recordedExchange
		parseChatRequest([]byte(`{"model":"m","response_format":{"type":"json_object"},"messages":[]}`), &objEx)
		if objEx.HasSchema || objEx.ResponseFormatType != "json_object" {
			t.Fatalf("expected HasSchema=false for type=json_object, got %+v", objEx)
		}
		var schemaEx recordedExchange
		parseChatRequest([]byte(`{"model":"m","response_format":{"type":"json_schema","json_schema":{"name":"place","schema":{"type":"object","properties":{"name":{"type":"string"},"city":{"type":"string"}}}}},"messages":[]}`), &schemaEx)
		if !schemaEx.HasSchema || !schemaEx.HasJSONSchemaFields("name", "city") || schemaEx.HasJSONSchemaFields("name", "missing") {
			t.Fatalf("unexpected json_schema parsing: %+v", schemaEx)
		}
	})

	t.Run("skill_isolation_verified", func(t *testing.T) {
		goodExs := []recordedExchange{
			{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{{Role: "system", Content: "coordinator"}}, ToolCalls: []recordedToolCall{{ID: "sub-1", Name: "skillisolation-child"}}},
			{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{{Role: "system", Content: "child"}}, ToolCalls: []recordedToolCall{{ID: "sk-1", Name: "skill_load"}}},
			{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{
				{Role: "system", Content: "[Loaded] demo-skill\nIf this body shows up it indicates a skill state leak across agents."},
				{Role: "tool", ToolCallID: "sk-1", Content: "loaded demo-skill"},
			}, AssistantText: "child done"},
			{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{
				{Role: "system", Content: "coordinator prompt without loaded skill"},
				{Role: "assistant", ToolCalls: []recordedToolCall{{ID: "sub-1", Name: "skillisolation-child"}}},
				{Role: "tool", ToolCallID: "sub-1", Content: "child done"},
			}, AssistantText: "coordinator done"},
		}
		if !skillIsolationVerified(goodExs) {
			t.Fatal("valid skill isolation exchanges rejected")
		}
		// Leaking [Loaded] demo-skill or body into post-child coordinator system message must fail.
		leaked := append([]recordedExchange(nil), goodExs...)
		leaked[3] = recordedExchange{
			StatusCode: 200, Kind: "chat",
			Messages: []recordedMessage{
				{Role: "system", Content: "coordinator prompt\n[Loaded] demo-skill\nskill state leak across agents"},
				{Role: "assistant", ToolCalls: []recordedToolCall{{ID: "sub-1", Name: "skillisolation-child"}}},
				{Role: "tool", ToolCallID: "sub-1", Content: "child done"},
			},
		}
		if skillIsolationVerified(leaked) {
			t.Fatal("accepted leaked skill body in post-child coordinator system message")
		}
	})

	t.Run("run_with_messages_verified", func(t *testing.T) {
		defMsgs := []recordedMessage{
			{Role: "system", Content: "You are a helpful math assistant."},
			{Role: "user", Content: "Hi, can you help with calculations?"},
			{Role: "assistant", Content: "Sure. I can add, subtract, multiply, divide, and compute power."},
		}
		goodExs := []recordedExchange{
			{StatusCode: 200, Kind: "chat", Messages: append(append([]recordedMessage(nil), defMsgs...), recordedMessage{Role: "user", Content: "Remember RWM-1 and calculate 16*13"}), ToolCalls: []recordedToolCall{{ID: "c1", Name: "calculate"}}},
			{StatusCode: 200, Kind: "chat", Messages: append(append([]recordedMessage(nil), defMsgs...), recordedMessage{Role: "tool", ToolCallID: "c1", Content: `{"result":208}`}), AssistantText: "208"},
			{StatusCode: 200, Kind: "chat", Messages: append(append([]recordedMessage(nil), defMsgs...),
				recordedMessage{Role: "user", Content: "Remember RWM-1 and calculate 16*13"},
				recordedMessage{Role: "assistant", Content: "208"},
				recordedMessage{Role: "user", Content: "What code?"},
			), AssistantText: "RWM-1"},
		}
		if !runWithMessagesVerified(goodExs, "208\nRWM-1\n", "RWM-1") {
			t.Fatal("valid RunWithMessages 2-turn history rejected")
		}
		// Replacing RunWithMessages with plain Run (missing caller defaultHistory) must fail.
		noDefault := append([]recordedExchange(nil), goodExs...)
		noDefault[0] = recordedExchange{StatusCode: 200, Kind: "chat", Messages: []recordedMessage{{Role: "user", Content: "Remember RWM-1"}}, ToolCalls: []recordedToolCall{{ID: "c1", Name: "calculate"}}}
		if runWithMessagesVerified(noDefault, "208\nRWM-1\n", "RWM-1") {
			t.Fatal("accepted missing caller-owned defaultHistory on Turn 1")
		}
	})

	t.Run("cross_process_session_recalled", func(t *testing.T) {
		goodOut := "Banner\nYou: Switched to session smoke-1\nYou: Assistant: TOK-1\nYou: Assistant: History TOK-1\nYou: "
		goodExs := []recordedExchange{
			{StatusCode: 200, Messages: []recordedMessage{{Role: "user", Content: "Remember TOK-1"}, {Role: "user", Content: "What codename?"}}, AssistantText: "TOK-1"},
			{StatusCode: 200, AssistantText: "History TOK-1"},
		}
		if !crossProcessSessionRecalled(goodOut, goodExs, "smoke-1", "TOK-1") {
			t.Fatal("valid cross-process session recall rejected")
		}
		if crossProcessSessionRecalled(strings.Replace(goodOut, "Assistant: TOK-1", "Assistant: ", 1), goodExs, "smoke-1", "TOK-1") {
			t.Fatal("accepted cross-process recall with an unprinted reply")
		}
		// Process B did not hydrate Turn 1 from DB -> must fail.
		emptyExs := []recordedExchange{
			{StatusCode: 200, Messages: []recordedMessage{{Role: "user", Content: "What codename?"}}, AssistantText: "TOK-1"},
			{StatusCode: 200, AssistantText: "History TOK-1"},
		}
		if crossProcessSessionRecalled(goodOut, emptyExs, "smoke-1", "TOK-1") {
			t.Fatal("accepted cross-process recall without DB-hydrated Turn 1 history")
		}
	})
}

func TestProxyEnvIsolation(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "real-chat-secret")
	t.Setenv("OPENAI_BASE_URL", "https://real-chat.example/v1")
	t.Setenv("OPENAI_EMBEDDING_API_KEY", "real-embed-secret")
	t.Setenv("OPENAI_EMBEDDING_BASE_URL", "https://real-embed.example/v1")
	t.Setenv("OPENAI_EMBEDDING_MODEL", "real-embed-model")

	proxy := startRecordingProxy(
		t,
		map[string]string{"OPENAI_BASE_URL": "https://real-chat.example/v1", "OPENAI_API_KEY": "real-chat-secret", "MODEL_NAME": "chat-m"},
		map[string]string{"OPENAI_BASE_URL": "https://real-embed.example/v1", "OPENAI_API_KEY": "real-embed-secret", "EMBEDDING_MODEL_NAME": "real-embed-model"},
	)
	f := fixture{
		binaries: map[string]string{"dummy": "/bin/true"},
		dir:      t.TempDir(),
		chat:     proxy.Env("chat-m"),
	}
	cmd := f.commandWith(t.Context(), "dummy", f.dir, nil)
	got := map[string]string{}
	for _, kv := range cmd.Env {
		k, v, _ := strings.Cut(kv, "=")
		got[k] = v
	}
	for _, secret := range []string{"real-chat-secret", "real-embed-secret", "https://real-chat.example/v1", "https://real-embed.example/v1"} {
		for k, v := range got {
			if strings.Contains(v, secret) {
				t.Fatalf("child env %s leaked upstream value %q", k, secret)
			}
		}
	}
	if got["OPENAI_BASE_URL"] != proxy.URL() || got["OPENAI_EMBEDDING_BASE_URL"] != proxy.URL() ||
		got["OPENAI_API_KEY"] != "smoke-proxy-key" || got["OPENAI_EMBEDDING_API_KEY"] != "smoke-proxy-key" ||
		got["OPENAI_EMBEDDING_MODEL"] != "real-embed-model" {
		t.Fatalf("unexpected proxy child env: base=%q embBase=%q key=%q embKey=%q embModel=%q",
			got["OPENAI_BASE_URL"], got["OPENAI_EMBEDDING_BASE_URL"], got["OPENAI_API_KEY"], got["OPENAI_EMBEDDING_API_KEY"], got["OPENAI_EMBEDDING_MODEL"])
	}
}

func TestRecordingProxy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		split    bool
		embedKey string
		wantAuth string
	}{
		{"shared gateway", false, "", "Bearer chat-key"},
		{"split gateways", true, "embed-key", "Bearer embed-key"},
		{"split gateways without key", true, "", ""},
		{"split gateways with blank key", true, "  ", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateway := func(allowedPath string) *httptest.Server {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var body struct {
						Model    string
						Stream   bool
						Input    []string
						Messages []struct{ Content string }
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
						return
					}
					if allowedPath != "" && r.URL.Path != allowedPath {
						t.Errorf("wrong upstream for %s", r.URL.Path)
					}
					switch r.URL.Path {
					case "/v1/embeddings":
						if r.Header.Get("Authorization") != tc.wantAuth {
							t.Error("unexpected embedding authorization")
						}
						if body.Model != "custom-embed" || len(body.Input) != 1 || body.Input[0] != "test" {
							t.Errorf("incorrect embedding upstream request: %+v", body)
						}
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}]}`)
					case "/v1/chat/completions":
						if body.Model != "chat" || len(body.Messages) != 1 || body.Messages[0].Content != "hello" || r.Header.Get("Authorization") != "Bearer chat-key" {
							t.Errorf("incorrect chat upstream request: %+v", body)
						}
						if body.Stream {
							w.Header().Set("Content-Type", "text/event-stream")
							_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi \",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"calc\",\"arguments\":\"{\\\"a\\\":\"}}]}}]}\n\n")
							_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"there\",\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"1}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
							_, _ = io.WriteString(w, "data: [DONE]\n\n")
						} else {
							w.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"hello back"},"finish_reason":"stop"}]}`)
						}
					default:
						t.Errorf("unexpected path %s", r.URL.Path)
					}
				}))
				t.Cleanup(srv.Close)
				return srv
			}
			chatPath := ""
			if tc.split {
				chatPath = "/v1/chat/completions"
			}
			chatURL := gateway(chatPath).URL + "/v1"
			embedURL := chatURL
			if tc.split {
				embedURL = gateway("/v1/embeddings").URL + "/v1"
			}
			t.Setenv("OPENAI_EMBEDDING_BASE_URL", embedURL)
			t.Setenv("OPENAI_EMBEDDING_API_KEY", tc.embedKey)
			t.Setenv("OPENAI_EMBEDDING_MODEL", "custom-embed")
			chat := map[string]string{"OPENAI_BASE_URL": chatURL, "OPENAI_API_KEY": "chat-key", "MODEL_NAME": "chat"}
			embed, err := embeddingSettings("", chat)
			if err != nil {
				t.Fatal(err)
			}
			proxy := startRecordingProxy(t, chat, embed)
			for _, req := range []struct{ path, body string }{
				{"/embeddings", `{"model":"text-embedding-3-small","input":["test"]}`},
				{"/chat/completions", `{"model":"chat","stream":false,"messages":[{"role":"user","content":"hello"}]}`},
				{"/chat/completions", `{"model":"chat","stream":true,"messages":[{"role":"user","content":"hello"}]}`},
			} {
				resp, err := http.Post(proxy.URL()+req.path, "application/json", strings.NewReader(req.body))
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("proxy %s: status=%d err=%v body=%s", req.path, resp.StatusCode, err, data)
				}
			}
			proxy.WaitIdle()
			if !proxy.AllHTTP2xx() {
				t.Fatalf("expected all proxy exchanges 2xx:\n%s", proxy.Summary())
			}
			if len(proxy.EmbeddingExchanges()) != 1 ||
				proxy.EmbeddingExchanges()[0].RequestModel != "text-embedding-3-small" ||
				proxy.EmbeddingExchanges()[0].ForwardedModel != "custom-embed" ||
				!strings.Contains(string(proxy.EmbeddingExchanges()[0].RawReq), `"text-embedding-3-small"`) ||
				!strings.Contains(string(proxy.EmbeddingExchanges()[0].ForwardedReq), `"custom-embed"`) ||
				proxy.EmbeddingExchanges()[0].EmbeddingCount != 1 {
				t.Fatalf("unexpected embedding recording: %+v", proxy.EmbeddingExchanges())
			}
			chats := proxy.ChatExchanges()
			if len(chats) != 2 || chats[0].AssistantText != "hello back" {
				t.Fatalf("unexpected non-streaming chat recording: %+v", chats)
			}
			if chats[1].AssistantText != "Hi there" || len(chats[1].ToolCalls) != 1 ||
				chats[1].ToolCalls[0].ID != "call_1" || chats[1].ToolCalls[0].Name != "calc" || chats[1].ToolCalls[0].Arguments != `{"a":1}` {
				t.Fatalf("unexpected SSE chat recording: %+v", chats[1])
			}
		})
	}
}

func TestRecordingProxyGatewayPath(t *testing.T) {
	for _, tc := range []struct{ base, want string }{
		{"/tenant%2Fpool/v1", "/tenant%2Fpool/v1/chat/completions?stream=true"},
		{"/v1/?api-version=preview", "/v1/chat/completions?api-version=preview&stream=true"},
	} {
		t.Run(tc.base, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.RequestURI != tc.want {
					t.Errorf("upstream request URI = %q, want %q", r.RequestURI, tc.want)
				}
				_, _ = io.WriteString(w, `{"choices":[]}`)
			}))
			defer upstream.Close()
			proxy := startRecordingProxy(t, map[string]string{"OPENAI_BASE_URL": upstream.URL + tc.base}, nil)
			resp, err := http.Post(proxy.URL()+"/v1/chat/completions?stream=true", "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("unexpected proxy status: %s", resp.Status)
			}
		})
	}
}

func TestInteractiveDriverCanceledOnExit(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{binaries: map[string]string{"child": bin}}
	// Running no tests makes the child exit successfully without reading stdin.
	f.executeInteractive(t, "child", t.TempDir(), nil, func(ctx context.Context, _ io.Writer, _ func() string) error {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(10 * time.Second):
			return fmt.Errorf("driver still waiting after child exit")
		}
	}, "-test.run=^$")
}

func TestProxyConcurrencyGate(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()

	makeProxy := func() *recordingProxy {
		cfg := map[string]string{"OPENAI_BASE_URL": upstream.URL + "/v1", "OPENAI_API_KEY": "k", "MODEL_NAME": "m"}
		return startRecordingProxy(t, cfg, cfg)
	}
	postChat := func(proxyURL string) {
		resp, err := http.Post(proxyURL+"/chat/completions", "application/json", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Errorf("post: %v", err)
			return
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
	}

	// Parallel callers must be observed with MaxConcurrentChat >= 2.
	pParallel := makeProxy()
	pParallel.HoldFirstChatUntilConcurrent(2, 2*time.Second)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			postChat(pParallel.URL())
		}()
	}
	wg.Wait()
	pParallel.WaitIdle()
	if pParallel.MaxConcurrentChat() < 2 {
		t.Fatalf("expected concurrent callers to reach MaxConcurrentChat >= 2, got %d", pParallel.MaxConcurrentChat())
	}

	// Serial callers must stay at MaxConcurrentChat == 1 even with the hold gate.
	pSerial := makeProxy()
	pSerial.HoldFirstChatUntilConcurrent(2, 80*time.Millisecond)
	postChat(pSerial.URL())
	postChat(pSerial.URL())
	pSerial.WaitIdle()
	if pSerial.MaxConcurrentChat() != 1 {
		t.Fatalf("expected serial callers to have MaxConcurrentChat == 1, got %d", pSerial.MaxConcurrentChat())
	}
}

func TestProxySummaryRedactsBeforeTruncation(t *testing.T) {
	const key = "SECRET-KEY-1234567890"
	p := &recordingProxy{chatKey: key}
	p.exchanges = []recordedExchange{{
		StatusCode:    200,
		AssistantText: strings.Repeat("a", 110) + key + "tail",
	}}
	if summary := p.Summary(); strings.Contains(summary, key[:10]) {
		t.Fatalf("summary leaks a key prefix across the truncation boundary: %s", summary)
	}
}

func TestSSEMultiLineData(t *testing.T) {
	t.Run("chat_text_and_tool_call", func(t *testing.T) {
		raw := []byte("data: {\"choices\":[{\"delta\":\n" +
			"data: {\"content\":\"Hi \",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\n" +
			"data: \"function\":{\"name\":\"calc\",\"arguments\":\"{}\"}}]}}]}\n\n" +
			"data: [DONE]\n\n")
		var ex recordedExchange
		parseChatResponse("text/event-stream", raw, &ex)
		if ex.AssistantText != "Hi " || len(ex.ToolCalls) != 1 ||
			ex.ToolCalls[0].ID != "call_1" || ex.ToolCalls[0].Name != "calc" {
			t.Fatalf("multi-line chat SSE lost text or tool call: %+v", ex)
		}
	})
	t.Run("responses_text", func(t *testing.T) {
		raw := []byte("data: {\"type\":\"response.output_text.delta\",\n" +
			"data: \"delta\":\"hello\"}\n\n")
		var ex recordedExchange
		parseResponsesResponse("text/event-stream", raw, &ex)
		if ex.AssistantText != "hello" {
			t.Fatalf("multi-line responses SSE lost text: %+v", ex)
		}
	})
}

func TestSSEDecodeErrors(t *testing.T) {
	t.Run("chat_malformed_json", func(t *testing.T) {
		var ex recordedExchange
		parseChatResponse("text/event-stream", []byte("data: {broken-json}\n\n"), &ex)
		if !strings.Contains(ex.Err, "decode SSE event") {
			t.Fatalf("expected a recorded chat decode error, got %q", ex.Err)
		}
	})
	t.Run("responses_malformed_json", func(t *testing.T) {
		var ex recordedExchange
		parseResponsesResponse("text/event-stream", []byte("data: {broken-json}\n\n"), &ex)
		if !strings.Contains(ex.Err, "decode SSE event") {
			t.Fatalf("expected a recorded responses decode error, got %q", ex.Err)
		}
	})
	t.Run("non_json_keepalive_ignored", func(t *testing.T) {
		var ex recordedExchange
		parseResponsesResponse("text/event-stream", []byte("data: ping\n\n"), &ex)
		if ex.Err != "" {
			t.Fatalf("keepalive payload should not be reported as a decode error: %q", ex.Err)
		}
	})
}
