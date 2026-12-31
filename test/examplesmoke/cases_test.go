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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func graphJoin(t *testing.T, f fixture) {
	out := f.execute(t, "graph/join_edge", "")
	if !regexp.MustCompile("(?m)^Final execution order: \\[start (a b|b a) join\\]$").MatchString(out) {
		t.Fatalf("expected both branches exactly once before join: %s", f.diagnostic([]byte(out)))
	}
}

func graphDOT(t *testing.T, f fixture) {
	f.execute(t, "graph/visualization", "")
	files, err := filepath.Glob(filepath.Join(f.dir, "visualization-*.dot"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one generated DOT file, got %v (%v)", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	edges := strings.ReplaceAll(string(data), "\"", "")
	for _, want := range []string{"digraph", "Visualization Demo", "prepare -> ask", "ask -> tools", "ask -> fallback"} {
		if !strings.Contains(edges, want) {
			t.Fatalf("DOT missing %q: %s", want, data)
		}
	}
}

func toolRetry(t *testing.T, f fixture) {
	out := f.execute(t, "llmagent_tool_call_retry", "", "-model", f.chat["MODEL_NAME"], "-location", "Shanghai", "-fail", "1", "-backoff", "10ms")
	f.requireProxyOK(t)
	weatherCalls := 0
	for _, ex := range f.proxy.ChatExchanges() {
		for _, tc := range ex.ToolCalls {
			if tc.Name == "get_weather" {
				weatherCalls++
			}
		}
	}
	if weatherCalls != 2 {
		t.Fatalf("expected 2 get_weather tool calls (without_retry + with_retry), got %d:\n%s", weatherCalls, f.proxy.Summary())
	}
	if err := checkRetry(out); err != nil {
		t.Fatalf("%v\n%s", err, f.diagnostic([]byte(out)))
	}
	t.Log("without_retry: tool_calls=1 tool_attempts=1 expected_attempts=1; with_retry: tool_calls=1 tool_attempts=2 expected_attempts=2")
}

func checkRetry(out string) error {
	_, both, ok := strings.Cut(out, "== without_retry ==")
	before, after, with := strings.Cut(both, "== with_retry ==")
	if !ok || !with {
		return fmt.Errorf("missing retry scenario headers")
	}
	for _, s := range []struct {
		name, log string
		attempts  int
		result    string
	}{
		{"without_retry", before, 1, "result: failed after 1 attempt(s)"},
		{"with_retry", after, 2, "result: succeeded after 2 attempt(s)"},
	} {
		if strings.Count(s.log, "llm tool call: ") != 1 || !strings.Contains(s.log, "llm tool call: get_weather args=") {
			return fmt.Errorf("%s: expected one get_weather request", s.name)
		}
		if strings.Count(s.log, "tool attempt ") != s.attempts || !strings.Contains(s.log, s.result) {
			return fmt.Errorf("%s: expected %d attempts and %q", s.name, s.attempts, s.result)
		}
		for i := 1; i <= s.attempts; i++ {
			if !strings.Contains(s.log, fmt.Sprintf("tool attempt %d for Shanghai\n", i)) {
				return fmt.Errorf("%s: missing Shanghai attempt %d", s.name, i)
			}
		}
	}
	_, tail, ok := strings.Cut(after, "tool response: ")
	line, _, _ := strings.Cut(tail, "\n")
	var response struct {
		Location, Forecast string
		Attempt            int
	}
	if !ok || json.Unmarshal([]byte(line), &response) != nil || response.Location != "Shanghai" || response.Forecast != "sunny" || response.Attempt != 2 {
		return fmt.Errorf("incorrect weather tool result")
	}
	return nil
}

func toolFilter(t *testing.T, f fixture) {
	out := f.execute(t, "toolfilter", "Please use the calculator tool to add 173 and 286, then answer with the result.\nexit\n", "-filter", "include-demo", "-model", f.chat["MODEL_NAME"])
	f.requireProxyOK(t)
	for _, ex := range f.proxy.ChatExchanges() {
		if slices.Contains(ex.ToolNames, "text_tool") {
			t.Fatalf("text_tool leaked into upstream OpenAI request #%d:\n%s", ex.Seq, f.proxy.Summary())
		}
	}
	if _, _, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "calculator" }); !ok {
		t.Fatalf("expected calculator tool roundtrip in recorded proxy traffic:\n%s", f.proxy.Summary())
	}
	requests := regexp.MustCompile("Tools in OpenAI request: \\[([^\\]]*)\\]").FindAllStringSubmatch(out, -1)
	visible := false
	for _, r := range requests {
		names := strings.Fields(r[1])
		if slices.Contains(names, "text_tool") {
			t.Fatal("text_tool was exposed in a model request")
		}
		visible = visible || slices.Contains(names, "calculator")
	}
	call := strings.Index(out, "→ calculator (ID:")
	lastRequest := strings.LastIndex(out, "Tools in OpenAI request:")
	if !visible || call < 0 || lastRequest <= call || strings.Contains(out, "❌ Error:") || !regexp.MustCompile("\\b459\\b").MatchString(out[lastRequest:]) {
		t.Fatalf("expected a filtered request, calculator call and answer 459\n%s", f.diagnostic([]byte(out)))
	}
	t.Logf("observed_model_requests=%d", len(requests))
}

func artifactSaveLoad(t *testing.T, f fixture) {
	out := f.execute(t, "artifact/savetext", "", "-model", f.chat["MODEL_NAME"])
	f.requireProxyOK(t)
	if strings.Contains(out, "❌ Error:") || !strings.Contains(out, "Found 1 artifact keys: [query]") || !strings.Contains(out, "Loaded artifact MimeType: text/plain, Data: Calculate 123 + 456 * 789\n") {
		t.Fatalf("expected saved query key and exact loaded original text\n%s", f.diagnostic([]byte(out)))
	}
}

func compactionRecovery(t *testing.T, f fixture) {
	out := f.execute(t, "context_compaction_recovery", "", "-model", f.chat["MODEL_NAME"])
	f.requireProxyOK(t)
	if !strings.Contains(out, "PASS: recovered compacted tool result") || !regexp.MustCompile("(?m)^tool_result_event_id=\\S+$").MatchString(out) || !regexp.MustCompile("(?m)^tool_call_id=\\S+$").MatchString(out) {
		t.Fatalf("expected the example's request and recovery checks to complete\n%s", f.diagnostic([]byte(out)))
	}
	if m := regexp.MustCompile("(?m)^captured_model_requests=([0-9]+)$").FindStringSubmatch(out); m != nil {
		t.Logf("observed_model_requests=%s", m[1])
	}
}

func a2aRoundtrip(t *testing.T, f fixture) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := f.command(ctx, "a2aagent/v1/server", "-host", addr, "-model", f.chat["MODEL_NAME"], "-streaming=false")
	var log bytes.Buffer
	cmd.Stdout = &log
	cmd.Stderr = &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var serverErr error
	go func() { serverErr = cmd.Wait(); close(done) }()
	defer func() {
		cancel()
		<-done
		if t.Failed() {
			t.Log(f.diagnostic(log.Bytes()))
		}
	}()
	readyCtx, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	for {
		select {
		case <-done:
			t.Fatalf("A2A server exited during startup: %v", serverErr)
		case <-readyCtx.Done():
			t.Fatalf("A2A server readiness: %v", readyCtx.Err())
		case <-time.After(50 * time.Millisecond):
		}
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			break
		}
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	tag := "SMOKE-" + hex.EncodeToString(random[:])
	out := f.execute(t, "a2aagent/v1/client", "Reply with exactly "+tag+" and nothing else.\n/exit\n", "-url", "http://"+addr)
	f.requireProxyOK(t)
	if !strings.Contains(out, "Connected to session_assistant at") || !strings.Contains(out, "Assistant: "+tag) {
		t.Fatalf("expected remote assistant to return the request token\n%s", f.diagnostic([]byte(out)))
	}
	select {
	case <-done:
		t.Fatalf("A2A server exited unexpectedly: %v", serverErr)
	default:
	}
}
