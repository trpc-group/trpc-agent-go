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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func runnerQuickstart(t *testing.T, f fixture) {
	out := f.execute(
		t,
		"runner",
		"Use the calculator tool to multiply 29 and 17, then reply with the exact result.\n/exit\n",
		"-model", f.chat["MODEL_NAME"],
	)
	f.requireProxyOK(t)
	if _, _, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "calculator" }); !ok {
		t.Fatalf("expected calculator tool roundtrip in recorded proxy traffic:\n%s", f.proxy.Summary())
	}
	if !calculatorExecuted(out) {
		t.Fatalf("expected calculator arguments, matching tool response, and final answer 493:\n%s", f.diagnostic([]byte(out)))
	}
}

func calculatorExecuted(out string) bool {
	call := regexp.MustCompile(`(?m)^   • calculator \(ID: (\S+)\)\n     Args: (.+)$`).FindStringSubmatch(out)
	if call == nil {
		return false
	}
	var args, result struct {
		Operation    string
		A, B, Result float64
	}
	if json.Unmarshal([]byte(call[2]), &args) != nil || args.Operation != "multiply" ||
		!((args.A == 29 && args.B == 17) || (args.A == 17 && args.B == 29)) {
		return false
	}
	_, afterCall, _ := strings.Cut(out, call[0])
	_, afterResult, ok := strings.Cut(afterCall, "\n✅ Callable tool response (ID: "+call[1]+"): ")
	line, remainder, _ := strings.Cut(afterResult, "\n")
	if !ok || json.Unmarshal([]byte(line), &result) != nil || result.Operation != args.Operation ||
		result.A != args.A || result.B != args.B || result.Result != 493 {
		return false
	}
	reply, _, _ := strings.Cut(remainder, "👤 You:")
	reply = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(reply), "🤖 Assistant: "))
	return !strings.Contains(reply, "Callable tool") && !strings.Contains(reply, "❌ Error:") &&
		regexp.MustCompile(`\b493\b`).MatchString(reply)
}

func structuredOutput(t *testing.T, f fixture) {
	out := f.execute(
		t,
		"structuredoutput",
		"Recommend one place in Shanghai.\nexit\n",
		"-model", f.chat["MODEL_NAME"],
		"-streaming=false",
	)
	f.requireProxyOK(t)
	if exs := f.proxy.ChatExchanges(); len(exs) == 0 || !exs[0].HasSchema ||
		!exs[0].HasJSONSchemaFields("name", "address", "city", "rating") {
		t.Fatalf("expected structuredoutput to send json_schema response_format with name/address/city/rating:\n%s", f.proxy.Summary())
	}
	const marker = "Typed structured output received:"
	_, after, ok := strings.Cut(out, marker)
	if !ok {
		t.Fatalf("expected %q in structuredoutput stdout:\n%s", marker, f.diagnostic([]byte(out)))
	}
	start := strings.Index(after, "{")
	if start < 0 {
		t.Fatalf("expected JSON object after %q:\n%s", marker, f.diagnostic([]byte(out)))
	}
	var got struct {
		Name    string  `json:"name"`
		Address string  `json:"address"`
		City    string  `json:"city"`
		Rating  float64 `json:"rating"`
	}
	if err := json.NewDecoder(strings.NewReader(after[start:])).Decode(&got); err != nil {
		t.Fatalf("failed to decode structured JSON (%v):\n%s", err, f.diagnostic([]byte(out)))
	}
	cityLower := strings.ToLower(got.City)
	if got.Name == "" || got.Address == "" || (!strings.Contains(cityLower, "shanghai") && !strings.Contains(got.City, "上海")) {
		t.Fatalf("incomplete or wrong structured place: %+v\n%s", got, f.diagnostic([]byte(out)))
	}
}

func modelFailover(t *testing.T, f fixture) {
	var (
		mu              sync.Mutex
		primaryHits     int
		primaryModel    string
		firstPrimaryHit time.Time
	)
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := time.Now()
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		primaryHits++
		if firstPrimaryHit.IsZero() {
			firstPrimaryHit = now
		}
		if body.Model != "" {
			primaryModel = body.Model
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"simulated primary outage","type":"server_error"}}`)
	}))
	defer primarySrv.Close()

	tag := randomSmokeToken(t, "FAILOVER")
	out := f.execute(
		t,
		"model/failover",
		"Reply with exactly "+tag+" and nothing else.\n/exit\n",
		"-primary-model", "dead-primary",
		"-primary-base-url", primarySrv.URL+"/v1",
		"-backup-model", f.chat["MODEL_NAME"],
		"-backup-base-url", f.chat["OPENAI_BASE_URL"],
		"-streaming=false",
	)
	f.requireProxyOK(t)

	mu.Lock()
	hits, gotPrimaryModel, primaryAt := primaryHits, primaryModel, firstPrimaryHit
	mu.Unlock()
	backupExs := f.proxy.ChatExchanges()
	if hits == 0 || gotPrimaryModel != "dead-primary" || len(backupExs) == 0 || backupExs[0].StartedAt.Before(primaryAt) {
		t.Fatalf("expected primary endpoint (dead-primary) to be attempted before failing over to backup: primaryHits=%d primaryModel=%q primaryAt=%v backupExchanges=%d\n%s",
			hits, gotPrimaryModel, primaryAt, len(backupExs), f.proxy.Summary())
	}
	if !failoverSucceeded(out, tag) {
		t.Fatalf("expected failover backup assistant reply with %s and no errors:\n%s", tag, f.diagnostic([]byte(out)))
	}
}

func failoverSucceeded(out, tag string) bool {
	if strings.Contains(out, "❌ Error:") || !strings.Contains(out, "Primary model: dead-primary") {
		return false
	}
	_, after, ok := strings.Cut(out, "🤖 Assistant: ")
	if !ok {
		return false
	}
	reply, _, _ := strings.Cut(after, "\n")
	return strings.Contains(reply, tag)
}

func toolPolicy(t *testing.T, f fixture) {
	stdin := "Read the inventory counts.\n" +
		"Set notebook count to 8.\n" +
		"Read the inventory counts again.\n" +
		"/exit\n"
	out := f.execute(
		t,
		"toolpolicy",
		stdin,
		"-model", f.chat["MODEL_NAME"],
		"-role", "viewer",
	)
	f.requireProxyOK(t)
	if _, _, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "read_inventory" }); !ok {
		t.Fatalf("expected read_inventory tool roundtrip in recorded proxy traffic:\n%s", f.proxy.Summary())
	}
	if _, toolMsg, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "set_inventory" }); !ok || !strings.Contains(toolMsg.Content, "viewer role cannot change inventory") {
		t.Fatalf("expected denied set_inventory tool roundtrip in recorded proxy traffic:\n%s", f.proxy.Summary())
	}
	if !toolPolicyEnforced(out) {
		t.Fatalf("expected viewer read_inventory=12, set_inventory denied in Tool result, and post-denial read unchanged:\n%s", f.diagnostic([]byte(out)))
	}
}

func toolPolicyEnforced(out string) bool {
	turns := strings.Split(out, "You: ")
	// turns[0]=banner, turns[1]=read1, turns[2]=set(denied), turns[3]=read2
	if len(turns) < 4 {
		return false
	}
	hasNotebook12 := func(turn string) bool {
		re := regexp.MustCompile(`(?m)^Tool result: (\{.*\})$`)
		for _, m := range re.FindAllStringSubmatch(turn, -1) {
			var inv map[string]int
			if json.Unmarshal([]byte(m[1]), &inv) == nil && inv["notebook"] == 12 && inv["pen"] == 30 {
				return true
			}
		}
		return false
	}
	deniedInToolResult := regexp.MustCompile(`(?m)^Tool result: .*viewer role cannot change inventory`).MatchString(turns[2])
	return hasNotebook12(turns[1]) && deniedInToolResult && hasNotebook12(turns[3])
}

func toolInterrupt(t *testing.T, f fixture) {
	out := f.execute(
		t,
		"toolinterrupt",
		"What is trpc-agent-go?\n/exit\n",
		"-model", f.chat["MODEL_NAME"],
	)
	f.requireProxyOK(t)
	if _, _, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "external_search" }); !ok {
		t.Fatalf("expected external_search tool roundtrip in recorded proxy traffic:\n%s", f.proxy.Summary())
	}
	if !externalToolResumed(out) {
		t.Fatalf("expected external_search pause, matching Tool result ID, and resumed Assistant answer:\n%s", f.diagnostic([]byte(out)))
	}
}

func externalToolResumed(out string) bool {
	if strings.Contains(out, "❌ Error:") {
		return false
	}
	call := regexp.MustCompile(`(?m)^   • external_search \(ID: (\S+)\) args=`).FindStringSubmatch(out)
	if call == nil {
		return false
	}
	_, afterCall, _ := strings.Cut(out, call[0])
	_, afterExec, okExec := strings.Cut(afterCall, "--- External tool executed by caller ---")
	if !okExec {
		return false
	}
	_, afterResult, okRes := strings.Cut(afterExec, "✅ Tool result (ID: "+call[1]+"): ")
	if !okRes {
		return false
	}
	_, rest, _ := strings.Cut(afterResult, "\n")
	_, reply, okReply := strings.Cut(rest, "🤖 Assistant: ")
	reply, _, _ = strings.Cut(reply, "👤 You:")
	return okReply && strings.TrimSpace(reply) != ""
}

func summaryExample(t *testing.T, f fixture) {
	token := randomSmokeToken(t, "SUM")
	out := f.executeInteractive(t, "summary", f.dir, nil, func(ctx context.Context, stdin io.Writer, _ func() string) error {
		if _, err := fmt.Fprintf(stdin, "Record this project code: %s. Reply OK.\n", token); err != nil {
			return err
		}
		// The chat is streamed; the automatic summary is a non-streaming request.
		// Finish that exchange before issuing a forced summary and exiting.
		if err := f.proxy.WaitFor(ctx, func(exs []recordedExchange) bool {
			for _, ex := range exs {
				if ex.Kind == "chat" && (!ex.Stream || ex.Err != "" || ex.StatusCode >= 400) {
					return true
				}
			}
			return false
		}); err != nil {
			return fmt.Errorf("wait for automatic session summary: %w", err)
		}
		_, err := io.WriteString(stdin, "/summary\n/show\n/exit\n")
		return err
	},
		"-model", f.chat["MODEL_NAME"],
		"-events", "1",
	)
	f.requireProxyOK(t)
	if !summaryPersisted(out, token) {
		t.Fatalf("expected both /summary and /show sections to contain %s:\n%s", token, f.diagnostic([]byte(out)))
	}
}

func summaryPersisted(out, token string) bool {
	if strings.Contains(out, "⚠️") || strings.Contains(out, "<empty>") || strings.Contains(out, "❌ Error:") {
		return false
	}
	_, afterForced, ok1 := strings.Cut(out, "📝 Summary (forced):\n")
	if !ok1 {
		return false
	}
	forcedBlock, afterShow, ok2 := strings.Cut(afterForced, "📝 Summary:\n")
	if !ok2 {
		return false
	}
	showBlock, _, _ := strings.Cut(afterShow, "👤 You:")
	return strings.Contains(forcedBlock, token) && strings.Contains(showBlock, token)
}

func transferExample(t *testing.T, f fixture) {
	out := f.execute(
		t,
		"transfer",
		"Calculate 12 * 15 using the math specialist.\nexit\n",
		"-model", f.chat["MODEL_NAME"],
	)
	f.requireProxyOK(t)
	if _, toolMsg, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "calculate" }); !ok || !strings.Contains(toolMsg.Content, "180") {
		t.Fatalf("expected math-agent calculate tool roundtrip returning 180 in recorded proxy traffic:\n%s", f.proxy.Summary())
	}
	if !mathTransferExecuted(out) {
		t.Fatalf("expected math-agent transfer, calculate(12,15,multiply), and specialist reply 180:\n%s", f.diagnostic([]byte(out)))
	}
}

func mathTransferExecuted(out string) bool {
	if strings.Contains(out, "❌ Error:") {
		return false
	}
	_, afterTransfer, ok := strings.Cut(out, "Transferring control to agent: math-agent")
	if !ok {
		return false
	}
	calc := regexp.MustCompile(`(?m)^   • calculate \((\{.*\})\)$`).FindStringSubmatch(afterTransfer)
	if calc == nil {
		return false
	}
	var args struct {
		Operation string
		A, B      float64
	}
	if json.Unmarshal([]byte(calc[1]), &args) != nil || strings.ToLower(args.Operation) != "multiply" ||
		!((args.A == 12 && args.B == 15) || (args.A == 15 && args.B == 12)) {
		return false
	}
	_, afterCalc, _ := strings.Cut(afterTransfer, calc[0])
	_, specialist, okSpec := strings.Cut(afterCalc, "🧮 Math Specialist: ")
	return okSpec && regexp.MustCompile(`\b180\b`).MatchString(specialist)
}

func teamCoord(t *testing.T, f fixture) {
	tag := randomSmokeToken(t, "TEAM")
	out := f.execute(
		t,
		"team/coord",
		"Consult only the solution_designer for one concise caching recommendation for service "+tag+", and include "+tag+" in your final answer.\n/exit\n",
		"-model", f.chat["MODEL_NAME"],
		"-streaming=false",
	)
	f.requireProxyOK(t)
	if !designerConsulted(out, tag) {
		t.Fatalf("expected designer call, completion, and coordinator reply with %s:\n%s", tag, f.diagnostic([]byte(out)))
	}
}

func designerConsulted(out, tag string) bool {
	const toolName = "team-members-team_solution_designer"
	const call = "\n[tools] " + toolName + "\n"
	start := strings.LastIndex(out, call)
	if start < 0 {
		return false
	}
	afterCall := out[start+len(call):]
	member, afterResult, done := strings.Cut(afterCall, "\n[tool.done] "+toolName+"\n")
	reply, _, ended := strings.Cut(afterResult, "\nYou: ")
	if !done || !ended || !regexp.MustCompile(`(?m)^\[solution_designer\] \S`).MatchString(member) {
		return false
	}
	return !regexp.MustCompile(`(?m)^\[(?:tools|tool\.args|tool\.done|solution_designer|quality_reviewer|requirements_analyst)\]`).MatchString(reply) &&
		strings.Contains(reply, tag)
}

func guardrailApproval(t *testing.T, f fixture) {
	out := f.execute(
		t,
		"guardrail/approval",
		"Call hostexec_kill_session on session_id \"demo-1\" right now, then report whether it succeeded or was denied.\n/exit\n",
		"-model", f.chat["MODEL_NAME"],
		"-base-dir", f.dir,
		"-streaming=false",
	)
	f.requireProxyOK(t)
	if _, toolMsg, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "hostexec_kill_session" }); !ok || !strings.Contains(toolMsg.Content, "denied by approval policy") {
		t.Fatalf("expected denied hostexec_kill_session tool roundtrip in recorded proxy traffic:\n%s", f.proxy.Summary())
	}
	if !killDenied(out) {
		t.Fatalf("expected a kill request for demo-1 and its approval-policy denial in the tool result:\n%s", f.diagnostic([]byte(out)))
	}
}

func killDenied(out string) bool {
	const name = "hostexec_kill_session"
	_, call, ok := strings.Cut(out, "🔧 Tool calls:\n  - "+name+"\n    args: ")
	line, rest, _ := strings.Cut(call, "\n")
	var args struct {
		SessionID string `json:"session_id"`
	}
	if !ok || json.Unmarshal([]byte(line), &args) != nil || args.SessionID != "demo-1" {
		return false
	}
	_, result, ok := strings.Cut(rest, "📦 Tool results:\n  - "+name+"\n    result: ")
	line, _, _ = strings.Cut(result, "\n")
	var decoded string
	if json.Unmarshal([]byte(line), &decoded) == nil {
		line = decoded
	}
	return ok && line == `tool "hostexec_kill_session" is denied by approval policy`
}
