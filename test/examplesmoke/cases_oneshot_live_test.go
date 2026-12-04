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
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func evalInMemory(t *testing.T, f fixture) {
	out := f.execute(t, "evaluation/inmemory", "", "-model", f.chat["MODEL_NAME"], "-runs", "1")
	f.requireProxyOK(t)
	for _, want := range []string{"✅ Evaluation completed", "Overall Status: passed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in evaluation/inmemory output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
}

func evalToolTrajectory(t *testing.T, f fixture) {
	dataDir := filepath.Join(f.exampleDir(t, "evaluation/tooltrajectory"), "data")
	outDir := filepath.Join(f.dir, "eval-traj-out")
	out := f.execute(
		t,
		"evaluation/tooltrajectory",
		"",
		"-data-dir", dataDir,
		"-output-dir", outDir,
		"-model", f.chat["MODEL_NAME"],
		"-runs", "1",
	)
	f.requireProxyOK(t)
	for _, want := range []string{"Evaluation completed with tool trajectory example", "Overall Status: passed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in evaluation/tooltrajectory output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
}

func evalToolMock(t *testing.T, f fixture) {
	dataDir := filepath.Join(f.exampleDir(t, "evaluation/toolmock"), "data")
	outDir := filepath.Join(f.dir, "eval-mock-out")
	out := f.execute(
		t,
		"evaluation/toolmock",
		"",
		"-data-dir", dataDir,
		"-output-dir", outDir,
		"-model", f.chat["MODEL_NAME"],
		"-runs", "1",
	)
	f.requireProxyOK(t)
	for _, want := range []string{"Evaluation completed with tool mock example", "Overall Status: passed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in evaluation/toolmock output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
}

func evalMetricExtension(t *testing.T, f fixture) {
	dataDir := filepath.Join(f.exampleDir(t, "evaluation/metricextension"), "data")
	outDir := filepath.Join(f.dir, "eval-ext-out")
	out := f.execute(
		t,
		"evaluation/metricextension",
		"",
		"-data-dir", dataDir,
		"-output-dir", outDir,
		"-model", f.chat["MODEL_NAME"],
		"-runs", "1",
	)
	f.requireProxyOK(t)
	for _, want := range []string{"Evaluation completed with metric extension", "Overall Status: passed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in evaluation/metricextension output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
}

func evalRouge(t *testing.T, f fixture) {
	dataDir := filepath.Join(f.exampleDir(t, "evaluation/rouge"), "data")
	outDir := filepath.Join(f.dir, "eval-rouge-out")
	out := f.execute(
		t,
		"evaluation/rouge",
		"",
		"-data-dir", dataDir,
		"-output-dir", outDir,
		"-model", f.chat["MODEL_NAME"],
		"-runs", "1",
	)
	f.requireProxyOK(t)
	if !strings.Contains(out, "Evaluation completed with ROUGE criterion") || !strings.Contains(out, "Overall Status: ") {
		t.Fatalf("expected ROUGE evaluation completion:\n%s", f.diagnostic([]byte(out)))
	}
	m := regexp.MustCompile(`score ([0-9]+\.[0-9]+)`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("expected numeric ROUGE score:\n%s", f.diagnostic([]byte(out)))
	}
	score, _ := strconv.ParseFloat(m[1], 64)
	if score <= 0 {
		t.Fatalf("expected positive ROUGE score, got %v:\n%s", score, f.diagnostic([]byte(out)))
	}
	files, err := filepath.Glob(filepath.Join(outDir, "*", "*.evalset_result.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("expected persisted evalset_result.json in %s, got %v (%v)", outDir, files, err)
	}
}

func knowledgeFileSource(t *testing.T, f fixture) {
	out := f.execute(t, "knowledge/sources/file-source", "", "-vectorstore", "inmemory")
	f.requireProxyOK(t)
	if len(f.proxy.EmbeddingExchanges()) == 0 {
		t.Fatalf("expected at least one /embeddings request through recording proxy:\n%s", f.proxy.Summary())
	}
	if _, _, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "knowledge_search" }); !ok {
		t.Fatalf("expected knowledge_search tool roundtrip in recorded proxy traffic:\n%s", f.proxy.Summary())
	}
	if !knowledgeSearchAnswered(out) {
		t.Fatalf("expected file-source document retrieval and an answer:\n%s", f.diagnostic([]byte(out)))
	}
}

// Knowledge demos print the response label before reading any events.
func knowledgeSearchAnswered(out string) bool {
	if strings.Contains(out, "Event error:") {
		return false
	}
	_, events, ok := strings.Cut(out, "🤖 Response: ")
	if !ok {
		return false
	}
	events, _, _ = strings.Cut(events, "\n✅ Data ")
	for _, call := range regexp.MustCompile(`(?m)^  - ID: (\S+)\n    Function: knowledge_search$`).FindAllStringSubmatch(events, -1) {
		_, afterCall, _ := strings.Cut(events, call[0])
		_, docs, matched := strings.Cut(afterCall, "📦 Tool Response (Tool Call ID: "+call[1]+", Tool: knowledge_search):\nDocuments:\n")
		if !matched {
			continue
		}
		end := regexp.MustCompile(`(?m)^Message: Found [1-9]\d* relevant document\(s\)\n`).FindStringIndex(docs)
		if end == nil || !strings.Contains(docs[:end[0]], "    text: ") {
			continue
		}
		answer := strings.TrimSpace(docs[end[1]:])
		if answer != "" && !strings.Contains(answer, "🔧 Tool Calls:") {
			return true
		}
	}
	return false
}

func knowledgeAgenticFilter(t *testing.T, f fixture) {
	out := f.execute(t, "knowledge/features/agentic-filter", "", "-vectorstore", "inmemory")
	f.requireProxyOK(t)
	if len(f.proxy.EmbeddingExchanges()) == 0 {
		t.Fatalf("expected /embeddings requests through recording proxy:\n%s", f.proxy.Summary())
	}
	if _, _, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "knowledge_search_with_agentic_filter" }); !ok {
		t.Fatalf("expected knowledge_search_with_agentic_filter roundtrip in proxy:\n%s", f.proxy.Summary())
	}
	if !agenticQueriesAnswered(out) {
		t.Fatalf("expected matching filters, retrieved documents and answers for all three queries:\n%s", f.diagnostic([]byte(out)))
	}
}

func agenticQueriesAnswered(out string) bool {
	if strings.Contains(out, "Event error:") || strings.Contains(out, "Query failed:") {
		return false
	}
	turns := regexp.MustCompile(`(?m)^[1-3]\. 🔍 Query: [^\n]+$`).Split(out, -1)
	if len(turns) != 4 {
		return false
	}
	for i, topic := range []string{"programming", "machine_learning", "programming"} {
		if !filteredQueryAnswered(turns[i+1], topic) {
			return false
		}
	}
	return true
}

func filteredQueryAnswered(turn, topic string) bool {
	const toolName = "knowledge_search_with_agentic_filter"
	calls := regexp.MustCompile(`(?m)^  - ID: (\S+)\n    Function: `+toolName+`\n    Arguments: (.+)$`).FindAllStringSubmatch(turn, -1)
	for _, call := range calls {
		var args struct{ Filter json.RawMessage }
		if json.Unmarshal([]byte(call[2]), &args) != nil || !filterTargetsTopic(args.Filter, topic) {
			continue
		}
		_, afterCall, _ := strings.Cut(turn, call[0])
		_, result, ok := strings.Cut(afterCall, "📦 Tool Response (Tool Call ID: "+call[1]+", Tool: "+toolName+"):\nDocuments:\n")
		if !ok {
			continue
		}
		end := regexp.MustCompile(`(?m)^Message: Found [1-9][0-9]* relevant document\(s\)\n`).FindStringIndex(result)
		if end == nil || strings.TrimSpace(result[end[1]:]) == "" || strings.Contains(result[end[1]:], "🔧 Tool Calls:") {
			continue
		}
		metas := regexp.MustCompile(`(?m)^    meta: (.+)$`).FindAllStringSubmatch(result[:end[0]], -1)
		if len(metas) == 0 {
			continue
		}
		matched := true
		for _, m := range metas {
			if !slices.Contains(strings.Split(m[1], ", "), "topic="+topic) {
				matched = false
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func filterTargetsTopic(raw json.RawMessage, topic string) bool {
	var cond struct {
		Field, Operator string
		Value           json.RawMessage
	}
	if json.Unmarshal(raw, &cond) != nil {
		return false
	}
	if cond.Operator == "and" || cond.Operator == "or" {
		var children []json.RawMessage
		if json.Unmarshal(cond.Value, &children) != nil || len(children) == 0 {
			return false
		}
		for _, child := range children {
			restrictsTopic := filterTargetsTopic(child, topic)
			if cond.Operator == "and" && restrictsTopic {
				return true
			}
			if cond.Operator == "or" && !restrictsTopic {
				return false
			}
		}
		return cond.Operator == "or"
	}
	field := strings.TrimPrefix(cond.Field, "metadata.")
	value := topic
	if field == "content_type" {
		value = "golang"
		if topic == "machine_learning" {
			value = "llm"
		}
	} else if field != "topic" {
		return false
	}
	var scalar string
	if cond.Operator == "eq" {
		return json.Unmarshal(cond.Value, &scalar) == nil && scalar == value
	}
	var list []string
	return cond.Operator == "in" && json.Unmarshal(cond.Value, &list) == nil && len(list) == 1 && list[0] == value
}

func pluginMessageMerger(t *testing.T, f fixture) {
	out := f.execute(t, "plugin/messagemerger", "", "-model", f.chat["MODEL_NAME"])
	f.requireProxyOK(t)
	exs := f.proxy.ChatExchanges()
	if !messageMergerRequestValid(exs) {
		t.Fatalf("expected merged message sequence in recorded upstream request:\n%s", f.proxy.Summary())
	}
	_, reply, ok := strings.Cut(out, "Assistant: ")
	if !ok || strings.TrimSpace(reply) == "" {
		t.Fatalf("expected non-empty assistant response from real model:\n%s", f.diagnostic([]byte(out)))
	}
}

func messageMergerRequestValid(exs []recordedExchange) bool {
	if len(exs) == 0 {
		return false
	}
	type msgPair struct{ role, content string }
	want := []msgPair{
		{"user", "Plan a one-day Hangzhou trip for me.\n\nI prefer trains and a budget under 500 RMB."},
		{"assistant", "Sure.\n\nWhat city are you departing from?"},
		{"user", "I will depart from Shanghai."},
	}
	var got []msgPair
	for _, m := range exs[0].Messages {
		if m.Role == "system" || m.Role == "developer" {
			continue
		}
		got = append(got, msgPair{m.Role, m.Content})
	}
	return slices.Equal(got, want)
}

func promptLateContext(t *testing.T, f fixture) {
	tag := randomSmokeToken(t, "LATE")
	out := f.execute(
		t,
		"prompt/late_context_messages",
		"",
		"-mode", "openai",
		"-model", f.chat["MODEL_NAME"],
		"-base-url", f.chat["OPENAI_BASE_URL"],
		"-api-key", f.chat["OPENAI_API_KEY"],
		"-rules", "Mandatory rule: include the exact verification token "+tag+" in your response.",
	)
	f.requireProxyOK(t)
	if len(f.proxy.ChatExchanges()) < 2 {
		t.Fatalf("expected at least 2 recorded chat turns:\n%s", f.proxy.Summary())
	}
	if !lateContextApplied(out, tag) {
		t.Fatalf("expected one per-turn rule immediately before the newest user message and the token in both answers:\n%s", f.diagnostic([]byte(out)))
	}
}

func lateContextApplied(out, tag string) bool {
	_, dumps, first := strings.Cut(out, "=== turn1 (late context run=1) ===\n")
	one, two, second := strings.Cut(dumps, "=== turn2 (late context run=2) ===\n")
	if !first || !second {
		return false
	}
	for i, dump := range []string{one, two} {
		rows := regexp.MustCompile(`(?m)^\d+ (\w+) +([^\n]+)$`).FindAllStringSubmatch(dump, -1)
		if len(rows) < 2 {
			return false
		}
		rule, user := rows[len(rows)-2], rows[len(rows)-1]
		current := fmt.Sprintf("(run=%d; injected via WithLateContextMessages;", i+1)
		if rule[1] != "user" || !strings.Contains(rule[2], current) || !strings.Contains(rule[2], tag) || user[1] != "user" {
			return false
		}
		for _, row := range rows[:len(rows)-2] {
			if row[1] == "user" && strings.Contains(row[2], "injected via WithLateContextMessages;") {
				return false
			}
		}
		_, answer, _ := strings.Cut(dump, user[0]+"\n")
		answer, _, _ = strings.Cut(answer, "\nTurn 2:")
		if !strings.Contains(answer, tag) {
			return false
		}
	}
	return true
}

func skillIsolation(t *testing.T, f fixture) {
	skillsRoot := filepath.Join(f.exampleDir(t, "skillisolation"), "skills")
	out := f.execute(t, "skillisolation", "", "-model", f.chat["MODEL_NAME"], "-skills-root", skillsRoot)
	f.requireProxyOK(t)
	for _, want := range []string{
		"[state summary]",
		"child loaded key present: true",
		"coordinator loaded key present: false",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q proving sub-agent skill isolation:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
	if !skillIsolationVerified(f.proxy.ChatExchanges()) {
		t.Fatalf("expected child agent to load demo-skill and post-child coordinator system prompt to exclude [Loaded] demo-skill and skill body:\n%s",
			f.proxy.Summary())
	}
}

// skillIsolationVerified checks upstream proxy traffic directly:
//   - the child sub-agent actually executed skill_load and received [Loaded] demo-skill + body in its prompt;
//   - the coordinator's subsequent request (after receiving the sub-agent tool result) must NOT contain
//     [Loaded] demo-skill or the skill body in its system/developer prompt.
func skillIsolationVerified(exs []recordedExchange) bool {
	if _, _, ok := exchangesHaveToolRoundtrip(exs, func(tc recordedToolCall) bool { return tc.Name == "skill_load" }); !ok {
		return false
	}
	const loadedMarker = "[Loaded] demo-skill"
	const bodySentinel = "skill state leak across agents"

	childSawSkill := false
	coordinatorCleanAfterChild := false
	for _, ex := range exs {
		sys := ""
		hasChildToolResult := false
		for _, m := range ex.Messages {
			if m.Role == "system" || m.Role == "developer" {
				sys += m.Content + "\n"
			}
			if m.Role == "assistant" {
				for _, tc := range m.ToolCalls {
					if tc.Name == "skillisolation-child" {
						hasChildToolResult = true
					}
				}
			}
		}
		if hasChildToolResult {
			// Verify a role="tool" message actually accompanied the child tool call in this coordinator request.
			toolReturned := false
			for _, m := range ex.Messages {
				if m.Role == "tool" && strings.TrimSpace(m.Content) != "" {
					toolReturned = true
					break
				}
			}
			if toolReturned {
				if strings.Contains(sys, loadedMarker) || strings.Contains(sys, bodySentinel) {
					return false
				}
				coordinatorCleanAfterChild = true
			}
		} else if strings.Contains(sys, loadedMarker) && strings.Contains(sys, bodySentinel) {
			childSawSkill = true
		}
	}
	return childSawSkill && coordinatorCleanAfterChild
}

func toolCallIDExample(t *testing.T, f fixture) {
	out := f.execute(
		t,
		"toolcallid",
		"",
		"-model", f.chat["MODEL_NAME"],
		"-streaming=false",
	)
	f.requireProxyOK(t)
	canonicalID, ok := toolCallIDExtract(out)
	if !ok {
		t.Fatalf("expected the same canonical ID in calculator call, execution and result 391:\n%s", f.diagnostic([]byte(out)))
	}
	if _, toolMsg, ok := exchangesHaveCanonicalizedToolRoundtrip(
		f.proxy.ChatExchanges(),
		func(tc recordedToolCall) bool { return tc.Name == "calculator" },
		canonicalID,
	); !ok || !strings.Contains(toolMsg.Content, "391") {
		t.Fatalf("expected canonicalized tool call ID %q and matching tool result 391 in recorded proxy traffic:\n%s", canonicalID, f.proxy.Summary())
	}
}

func toolCallIDPropagated(out string) bool {
	_, ok := toolCallIDExtract(out)
	return ok
}

func toolCallIDExtract(out string) (string, bool) {
	calls := regexp.MustCompile(`(?m)^\[event\] tool_call tool=calculator call_id=(trpc-agent-go-toolcall\S+) args=`).FindAllStringSubmatch(out, -1)
	if len(calls) != 1 {
		return "", false
	}
	id := calls[0][1]
	executed := regexp.MustCompile(`(?m)^\[tool\] tool=calculator call_id=` + regexp.QuoteMeta(id) + ` operation=multiply (?:a=17 b=23|a=23 b=17)$`).MatchString(out)
	_, result, ok := strings.Cut(out, "[event] tool_result call_id="+id+" result=")
	line, reply, _ := strings.Cut(result, "\n")
	var got struct{ Result float64 }
	if !executed || !ok || json.Unmarshal([]byte(line), &got) != nil || got.Result != 391 ||
		!regexp.MustCompile(`(?m)^\[assistant\] .*\b391\b`).MatchString(reply) {
		return "", false
	}
	return id, true
}

func sessionHook(t *testing.T, f fixture) {
	out := f.execute(t, "session/hook", "", "-model", f.chat["MODEL_NAME"], "-session", "inmemory")
	f.requireProxyOK(t)
	for _, want := range []string{
		"=== Step 1: Normal request ===",
		"=== Step 2: Request with prohibited word ===",
		"[Hook] Marked user message as violation",
		"[Hook] Filtered ",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in session/hook output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
	// Verify via proxy that Steps 3 & 4 never sent the prohibited Step 2 message to the model.
	exs := f.proxy.ChatExchanges()
	if !prohibitedMessageFilteredFromModel(exs) {
		t.Fatalf("expected prohibited message from Step 2 to be filtered from Step 3/4 model requests:\n%s", f.proxy.Summary())
	}
}

func prohibitedMessageFilteredFromModel(exs []recordedExchange) bool {
	if len(exs) < 4 {
		return false
	}
	hasProhibited := func(ex recordedExchange) bool {
		for _, m := range ex.Messages {
			if strings.Contains(strings.ToLower(m.Content), "pirated serial number") {
				return true
			}
		}
		return false
	}
	return hasProhibited(exs[1]) && !hasProhibited(exs[2]) && !hasProhibited(exs[3])
}

func sessionEventLimit(t *testing.T, f fixture) {
	out := f.execute(t, "session/eventlimit", "", "-model", f.chat["MODEL_NAME"], "-session", "inmemory", "-limit", "4")
	f.requireProxyOK(t)
	re := regexp.MustCompile(`Events in session: (\d+)`)
	matches := re.FindAllStringSubmatch(out, -1)
	if len(matches) < 4 {
		t.Fatalf("expected 4 event count observations in session/eventlimit:\n%s", f.diagnostic([]byte(out)))
	}
	maxSeen := 0
	for _, m := range matches {
		n, _ := strconv.Atoi(m[1])
		if n > maxSeen {
			maxSeen = n
		}
		if n > 4 {
			t.Fatalf("session event count %d exceeded configured limit 4:\n%s", n, f.diagnostic([]byte(out)))
		}
	}
	if maxSeen < 2 {
		t.Fatalf("expected session events to accumulate up to limit, maxSeen=%d:\n%s", maxSeen, f.diagnostic([]byte(out)))
	}
	if !slidingWindowEvictedEarliest(out, f.proxy.ChatExchanges()) {
		t.Fatalf("expected earliest turn ('My name is Alice.') to be evicted from session window and Phase 3 model requests:\n%s\n%s",
			f.diagnostic([]byte(out)), f.proxy.Summary())
	}
}

func slidingWindowEvictedEarliest(out string, exs []recordedExchange) bool {
	_, phase2, ok := strings.Cut(out, "Phase 2: verify sliding window")
	if !ok {
		return false
	}
	windowDump, _, ok := strings.Cut(phase2, "Phase 3: test what the assistant remembers")
	if !ok {
		return false
	}
	if strings.Contains(windowDump, "My name is Alice.") || !strings.Contains(windowDump, "My favorite color is blue.") {
		return false
	}
	if len(exs) < 6 {
		return false
	}
	sawColorQuestionWithRetainedContext := false
	// Phase 3 requests (exs[4:]) must not receive the evicted Turn 1 user message,
	// and the color-recall request must actually carry the retained recent turn.
	for _, ex := range exs[4:] {
		hasEvicted := false
		hasRetainedColor := false
		asksColor := false
		for _, m := range ex.Messages {
			if strings.Contains(m.Content, "My name is Alice.") {
				hasEvicted = true
			}
			if strings.Contains(m.Content, "My favorite color is blue.") {
				hasRetainedColor = true
			}
		}
		if len(ex.Messages) > 0 && strings.Contains(strings.ToLower(ex.Messages[len(ex.Messages)-1].Content), "favorite color") {
			asksColor = true
		}
		if hasEvicted {
			return false
		}
		if asksColor && hasRetainedColor {
			sawColorQuestionWithRetainedContext = true
		}
	}
	return sawColorQuestionWithRetainedContext
}
