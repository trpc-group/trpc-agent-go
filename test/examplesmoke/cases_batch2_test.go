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
	"strings"
	"testing"
)

func responsesTools(t *testing.T, f fixture) {
	out := f.execute(
		t,
		"openairesponses/tools",
		"Use the calculator tool to compute 17 * 23, then reply with the exact number.\n/exit\n",
		"-model", f.chat["MODEL_NAME"],
	)
	f.requireProxyOK(t)
	if !responsesProtocolToolRoundtrip(f.proxy.ChatExchanges(), f.proxy.ResponsesExchanges()) {
		t.Fatalf("expected calculator tool roundtrip strictly over /responses (no /chat/completions fallback):\n%s", f.proxy.Summary())
	}
	if !responsesCalculatorExecuted(out) {
		t.Fatalf("expected Responses calculator call, matching tool result 391, and assistant answer 391:\n%s", f.diagnostic([]byte(out)))
	}
}

func responsesProtocolToolRoundtrip(allChat, responsesOnly []recordedExchange) bool {
	if len(responsesOnly) < 2 || len(allChat) != len(responsesOnly) {
		return false
	}
	_, toolMsg, ok := exchangesHaveToolRoundtrip(responsesOnly, func(tc recordedToolCall) bool { return tc.Name == "calculator" })
	return ok && strings.Contains(toolMsg.Content, "391")
}

func responsesCalculatorExecuted(out string) bool {
	call := regexp.MustCompile(`Tool call: calculator \(ID: (\S+)\)\n  Args: ([^\n]+)`).FindStringSubmatch(out)
	if call == nil {
		return false
	}
	var args struct {
		Operation string
		A, B      float64
	}
	if json.Unmarshal([]byte(call[2]), &args) != nil || strings.ToLower(args.Operation) != "multiply" ||
		!((args.A == 17 && args.B == 23) || (args.A == 23 && args.B == 17)) {
		return false
	}
	_, afterCall, _ := strings.Cut(out, call[0])
	_, afterResult, ok := strings.Cut(afterCall, "\nTool result: calculator (ID: "+call[1]+"): ")
	if !ok {
		return false
	}
	line, rest, _ := strings.Cut(afterResult, "\n")
	var res struct{ Value float64 }
	if json.Unmarshal([]byte(line), &res) != nil || res.Value != 391 {
		return false
	}
	idx := strings.LastIndex(rest, "Assistant: ")
	if idx < 0 {
		return false
	}
	reply, _, _ := strings.Cut(rest[idx+len("Assistant: "):], "\nYou:")
	return !strings.Contains(out, "Error:") && regexp.MustCompile(`\b391\b`).MatchString(reply)
}

func sessionSimple(t *testing.T, f fixture) {
	token := randomSmokeToken(t, "SESS")
	stdin := "Remember the codename " + token + ". Reply with ONLY the word OK.\n" +
		"What codename did I ask you to remember? Reply with ONLY the exact codename.\n" +
		"/history\n" +
		"/exit\n"
	out := f.execute(
		t,
		"session/simple",
		stdin,
		"-model", f.chat["MODEL_NAME"],
		"-session", "inmemory",
	)
	f.requireProxyOK(t)
	exs := f.proxy.ChatExchanges()
	if len(exs) < 2 || !messagesContainText(exs[1].Messages, token) {
		t.Fatalf("expected session/simple Turn 2 model request to carry Turn 1 token %s:\n%s", token, f.proxy.Summary())
	}
	if len(exs) < 3 || !sessionRepliesShown(out, exs[1].AssistantText, exs[len(exs)-1].AssistantText, token) {
		t.Fatalf("expected session/simple Turn 2 and /history to recall %s:\n%s", token, f.diagnostic([]byte(out)))
	}
}

// Both scripts send one setup command before the recall and /history turns.
func sessionRepliesShown(out, recall, history, token string) bool {
	const prompt = "\nYou: "
	if strings.Contains(out, "\nError:") {
		return false
	}
	_, out, ok := strings.Cut(out, prompt)
	if !ok {
		return false
	}
	for _, reply := range []string{recall, history} {
		_, turn, ok := strings.Cut(out, prompt)
		if !ok || !strings.Contains(reply, token) {
			return false
		}
		// Consume the full recorded reply before looking for the next prompt.
		// A history recap can itself contain a line beginning with "You: ".
		before, printed, shown := strings.Cut(turn, "Assistant: ")
		if !shown || strings.Contains(before, prompt) {
			return false
		}
		out, ok = strings.CutPrefix(printed, reply)
		if !ok {
			return false
		}
	}
	return true
}

func memorySimple(t *testing.T, f fixture) {
	token := randomSmokeToken(t, "MEM")
	stdin := "Remember that my favorite debugging tool is " + token + ". Use memory_add to save this to memory and confirm.\n" +
		"/new\n" +
		"Use memory_search to recall my favorite debugging tool. Reply with only its exact name on one line.\n" +
		"/exit\n"
	out := f.execute(
		t,
		"memory/simple",
		stdin,
		"-model", f.chat["MODEL_NAME"],
		"-memory", "inmemory",
	)
	f.requireProxyOK(t)
	if _, toolMsg, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "memory_add" }); !ok || !strings.Contains(toolMsg.Content, token) {
		t.Fatalf("expected memory_add tool roundtrip saving %s in recorded proxy traffic:\n%s", token, f.proxy.Summary())
	}
	if _, toolMsg, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "memory_search" }); !ok || !strings.Contains(toolMsg.Content, token) {
		t.Fatalf("expected memory_search tool roundtrip returning %s in recorded proxy traffic:\n%s", token, f.proxy.Summary())
	}
	if exs := f.proxy.ChatExchanges(); len(exs) < 4 || strings.TrimSpace(exs[len(exs)-1].AssistantText) != token {
		t.Fatalf("expected final assistant reply to be %q in recorded proxy traffic:\n%s", token, f.proxy.Summary())
	}
	if !memoryRecalled(out, token) {
		t.Fatalf("expected a distinct session and recalled name %s in its final reply:\n%s", token, f.diagnostic([]byte(out)))
	}
}

func memoryRecalled(out, token string) bool {
	switchLine := regexp.MustCompile(`🆕 Started new memory session!\n   Previous: (\S+)\n   Current: +(\S+)\n`).FindStringSubmatch(out)
	if switchLine == nil || switchLine[1] == switchLine[2] {
		return false
	}
	before, after, _ := strings.Cut(out, switchLine[0])
	_, turn, ok := strings.Cut(after, "👤 You: ")
	reply, _, ended := strings.Cut(turn, "👤 You: ")
	if !ok || !ended {
		return false
	}
	var added struct{ Memory string }
	var recalled struct{ Results []struct{ Memory string } }
	if !memoryToolResult(before, "memory_add", &added) || !strings.Contains(added.Memory, token) ||
		!memoryToolResult(reply, "memory_search", &recalled) {
		return false
	}
	foundInResults := false
	for _, item := range recalled.Results {
		if strings.Contains(item.Memory, token) {
			foundInResults = true
			break
		}
	}
	if !foundInResults {
		return false
	}
	// Extract the final assistant answer after the last memory_search tool response line.
	// examples/memory/simple may omit a second "🤖 Assistant: " prefix after tool output.
	searchCall := regexp.MustCompile(`(?m)^   • memory_search \(ID: (\S+)\)$`).FindStringSubmatch(reply)
	if searchCall == nil {
		return false
	}
	_, afterRespLine, ok := strings.Cut(reply, "\n✅ Memory tool response (ID: "+searchCall[1]+"): ")
	if !ok {
		return false
	}
	_, finalText, _ := strings.Cut(afterRespLine, "\n")
	finalText = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(finalText), "🤖 Assistant:"))
	return finalText == token
}

func memoryToolResult(turn, name string, result any) bool {
	call := regexp.MustCompile(`(?m)^   • ` + regexp.QuoteMeta(name) + ` \(ID: (\S+)\)$`).FindStringSubmatch(turn)
	if call == nil {
		return false
	}
	_, after, _ := strings.Cut(turn, call[0])
	_, raw, ok := strings.Cut(after, "\n✅ Memory tool response (ID: "+call[1]+"): ")
	line, _, _ := strings.Cut(raw, "\n")
	return ok && json.Unmarshal([]byte(line), result) == nil
}

func skillRunExample(t *testing.T, f fixture) {
	skillsRoot := filepath.Join(f.exampleDir(t, "skillrun"), "skills")
	workRoot := filepath.Join(f.dir, "ws")
	// Omit the exact shell command so the agent must read python_math/SKILL.md.
	stdin := "Load the python_math skill and use its Fibonacci script to write the first 8 Fibonacci numbers (starting from 0) to out/fib.txt inside the workspace. Confirm once done.\n/exit\n"
	out := f.execute(
		t,
		"skillrun",
		stdin,
		"-model", f.chat["MODEL_NAME"],
		"-skills-root", skillsRoot,
		"-executor", "local",
		"-trusted-local=true",
		"-trusted-root", workRoot,
	)
	f.requireProxyOK(t)
	if !skillLoadExecuted(out) {
		t.Fatalf("expected actual skill_load tool invocation and response in skillrun output:\n%s", f.diagnostic([]byte(out)))
	}
	found := false
	want := "0\n1\n1\n2\n3\n5\n8\n13"
	_ = filepath.WalkDir(workRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(filepath.ToSlash(path), "/out/fib.txt") {
			data, readErr := os.ReadFile(path)
			if readErr == nil && strings.TrimSpace(string(data)) == want {
				found = true
				return filepath.SkipAll
			}
		}
		return nil
	})
	if !found {
		t.Fatalf("expected exact Fibonacci artifact 0..13 under %s:\n%s", workRoot, f.diagnostic([]byte(out)))
	}
}

func skillLoadExecuted(out string) bool {
	call := regexp.MustCompile(`(?m)^   • skill_load \(ID: (\S+)\)$`).FindStringSubmatch(out)
	if call == nil {
		return false
	}
	_, after, _ := strings.Cut(out, call[0])
	return strings.Contains(after, "✅ CallableTool response (ID: "+call[1]+"):")
}

func graphMCPTool(t *testing.T, f fixture) {
	workDir := f.exampleDir(t, "graph/mcptool")
	out := f.executeWith(
		t,
		"graph/mcptool",
		workDir,
		nil,
		"What is the weather in Tokyo? Use the get_weather tool.\nexit\n",
		"-model", f.chat["MODEL_NAME"],
	)
	f.requireProxyOK(t)
	if _, _, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "get_weather" }); !ok {
		t.Fatalf("expected MCP get_weather tool roundtrip in recorded proxy traffic:\n%s", f.proxy.Summary())
	}
	exs := f.proxy.ChatExchanges()
	if len(exs) < 2 || !strings.Contains(strings.ToLower(exs[len(exs)-1].AssistantText), "tokyo") {
		t.Fatalf("expected final assistant reply mentioning Tokyo in recorded proxy traffic:\n%s", f.proxy.Summary())
	}
	if !mcpWeatherExecuted(out, exs[len(exs)-1].AssistantText) {
		t.Fatalf("expected STDIO MCP get_weather tool call, matching response, and displayed final answer:\n%s", f.diagnostic([]byte(out)))
	}
}

func mcpWeatherExecuted(out, finalAnswer string) bool {
	if strings.Contains(out, "❌ Error:") {
		return false
	}
	call := regexp.MustCompile(`🔧 MCP tool calls:\n   • get_weather \(ID: (\S+)\)`).FindStringSubmatch(out)
	if call == nil {
		return false
	}
	_, afterCall, _ := strings.Cut(out, call[0])
	_, afterResp, ok := strings.Cut(afterCall, "✅ Tool response (ID: "+call[1]+"): ")
	if !ok {
		return false
	}
	turn, _, _ := strings.Cut(afterResp, "\n📄 Request: ")
	respLine, displayed, _ := strings.Cut(turn, "\n")
	if last := strings.LastIndex(turn, "\n✅ Tool response (ID: "); last >= 0 {
		_, displayed, _ = strings.Cut(turn[last+1:], "\n")
	}
	return strings.Contains(strings.ToLower(respLine), "tokyo") &&
		finalAnswer != "" && strings.Contains(displayed, finalAnswer)
}

func aguiRoundtrip(t *testing.T, f fixture) {
	addr := reserveLocalAddr(t)
	stop := f.startTCPServer(
		t,
		"agui/server/default",
		addr,
		"-address", addr,
		"-model", f.chat["MODEL_NAME"],
		"-stream=true",
	)
	defer stop()

	tag := randomSmokeToken(t, "AGUI")
	out := f.execute(
		t,
		"agui/client/raw",
		"Reply with exactly "+tag+" and nothing else.\nexit\n",
		"-endpoint", "http://"+addr+"/agui",
	)
	f.requireProxyOK(t)
	for _, want := range []string{"[RUN_STARTED]", "[TEXT_MESSAGE_START]", "[TEXT_MESSAGE_END]", "[RUN_FINISHED]"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in AG-UI client output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
	reChunk := regexp.MustCompile(`\[TEXT_MESSAGE_CONTENT\]\s+message_id=\S+\s+(.*)`)
	var assembled strings.Builder
	for _, m := range reChunk.FindAllStringSubmatch(out, -1) {
		assembled.WriteString(m[1])
	}
	if !strings.Contains(assembled.String(), tag) {
		t.Fatalf("expected reassembled AG-UI SSE text to contain %q, got %q\n%s", tag, assembled.String(), f.diagnostic([]byte(out)))
	}
}
