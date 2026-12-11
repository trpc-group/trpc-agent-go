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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func openaiServerRoundtrip(t *testing.T, f fixture) {
	addr := reserveLocalAddr(t)
	stop := f.startTCPServer(
		t,
		"openaiserver",
		addr,
		"-addr", addr,
		"-model", f.chat["MODEL_NAME"],
	)
	defer stop()

	tag := randomSmokeToken(t, "OAISRV")
	reqBody, err := json.Marshal(map[string]any{
		"model": f.chat["MODEL_NAME"],
		"messages": []map[string]string{
			{"role": "user", "content": "Reply with ONLY the exact token: " + tag},
		},
		"stream": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 90 * time.Second}
	resp, err := client.Post("http://"+addr+"/v1/chat/completions", "application/json", bytes.NewReader(reqBody))
	if err != nil {
		t.Fatalf("POST /v1/chat/completions failed: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected HTTP status %d: %s", resp.StatusCode, string(body))
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Choices) == 0 {
		t.Fatalf("invalid OpenAI server response (%v): %s", err, string(body))
	}
	if !strings.Contains(parsed.Choices[0].Message.Content, tag) {
		t.Fatalf("expected OpenAI server reply to contain %s, got %q", tag, parsed.Choices[0].Message.Content)
	}
	f.requireProxyOK(t)
}

func (f fixture) startTCPServerInDir(t *testing.T, entry, workDir, addr string, args ...string) (stop func(), logs func() string) {
	t.Helper()
	requireFreeAddr(t, addr)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	cmd := f.commandWith(ctx, entry, workDir, nil, args...)
	var logBuf bytes.Buffer
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	var serverErr error
	go func() {
		serverErr = cmd.Wait()
		close(done)
	}()
	stopped := false
	cleanup := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		<-done
		if t.Failed() {
			t.Log(f.diagnostic(logBuf.Bytes()))
		}
	}
	t.Cleanup(cleanup)
	readLogs := func() string {
		cleanup()
		return logBuf.String()
	}

	readyCtx, stopReady := context.WithTimeout(ctx, 20*time.Second)
	defer stopReady()
	for {
		select {
		case <-done:
			t.Fatalf("%s exited during startup: %v\n%s", entry, serverErr, f.diagnostic(logBuf.Bytes()))
		case <-readyCtx.Done():
			cleanup()
			t.Fatalf("%s readiness on %s: %v\n%s", entry, addr, readyCtx.Err(), f.diagnostic(logBuf.Bytes()))
		case <-time.After(50 * time.Millisecond):
		}
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return cleanup, readLogs
		}
	}
}

func openapiToolRoundtrip(t *testing.T, f fixture) {
	mockDir := f.exampleDir(t, "openapitool/mockserver")
	specPath := filepath.Join(f.exampleDir(t, "openapitool"), "petstore3.yaml")
	stop, serverLogs := f.startTCPServerInDir(t, "openapitool/mockserver", mockDir, "127.0.0.1:8080")
	defer stop()

	out := f.execute(
		t,
		"openapitool",
		"Find pets with status available and list at least one pet name.\n/exit\n",
		"-model", f.chat["MODEL_NAME"],
		"-base_url", f.chat["OPENAI_BASE_URL"],
		"-api_token", f.chat["OPENAI_API_KEY"],
		"-openapi_spec", specPath,
	)
	mockLog := serverLogs()
	f.requireProxyOK(t)
	if strings.Contains(out, "❌ Error:") {
		t.Fatalf("openapitool reported error:\n%s", f.diagnostic([]byte(out)))
	}
	if !strings.Contains(mockLog, "Handling GET /api/v3/pet/findByStatus") || !strings.Contains(mockLog, "Response Status: 200") {
		t.Fatalf("expected mockserver to handle GET /api/v3/pet/findByStatus with 200:\n%s", f.diagnostic([]byte(mockLog)))
	}
	_, reply, ok := strings.Cut(out, "🤖 Assistant: ")
	if !ok || !strings.Contains(reply, "Pet 1") {
		t.Fatalf("expected assistant reply mentioning Pet 1 from mockserver:\n%s", f.diagnostic([]byte(out)))
	}
}

func trpcAgentRoundtrip(t *testing.T, f fixture) {
	// examples/trpcagent/client connects to 127.0.0.1:8080.
	stop := f.startTCPServer(
		t,
		"trpcagent/server",
		"127.0.0.1:8080",
		"-address", "127.0.0.1:8080",
		"-model", f.chat["MODEL_NAME"],
	)
	defer stop()

	out := f.execute(t, "trpcagent/client", "")
	f.requireProxyOK(t)
	if _, toolMsg, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "calculator" }); !ok || !strings.Contains(toolMsg.Content, "84") {
		t.Fatalf("expected remote trpcagent server to execute calculator returning 84:\n%s", f.proxy.Summary())
	}
	if strings.Contains(out, "failed") || !strings.Contains(out, "structure:") || !regexp.MustCompile(`\b84\b`).MatchString(out) {
		t.Fatalf("expected trpcagent client to describe remote app and compute 12*7=84:\n%s", f.diagnostic([]byte(out)))
	}
}

func acpServerClientFiles(t *testing.T, f fixture) {
	workDir := filepath.Join(f.dir, "acp-ws")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The client launches its server with `go run ./server`. Build it first so
	// compilation is not charged to the scenario's 3-minute model budget.
	prebuildACPServer(t, f)
	started := time.Now()
	defer func() {
		if t.Failed() {
			t.Logf("ACP clientfiles scenario elapsed=%s", time.Since(started).Round(time.Millisecond))
		}
	}()
	out := f.execute(
		t,
		"acpserver/clientfiles/client",
		"",
		"-model", f.chat["MODEL_NAME"],
		"-workspace", workDir,
	)
	f.requireProxyOK(t)
	if _, _, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "trpc_acp_read_text_file" }); !ok {
		t.Fatalf("expected trpc_acp_read_text_file tool roundtrip in recorded proxy traffic:\n%s", f.proxy.Summary())
	}
	if _, _, ok := f.proxy.HasToolRoundtrip(func(tc recordedToolCall) bool { return tc.Name == "trpc_acp_write_text_file" }); !ok {
		t.Fatalf("expected trpc_acp_write_text_file tool roundtrip in recorded proxy traffic:\n%s", f.proxy.Summary())
	}
	for _, want := range []string{
		"[tool call] trpc_acp_read_text_file",
		"[tool call] trpc_acp_write_text_file",
		"stop reason: end_turn",
		"[client] verified copied.txt",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in ACP clientfiles output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
	foundCopied := false
	_ = filepath.WalkDir(workDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Base(path) != "copied.txt" {
			return nil
		}
		if data, readErr := os.ReadFile(path); readErr == nil && strings.TrimSpace(string(data)) != "" {
			foundCopied = true
			return filepath.SkipAll
		}
		return nil
	})
	if !foundCopied {
		t.Fatalf("expected non-empty copied.txt artifact under %s:\n%s", workDir, f.diagnostic([]byte(out)))
	}
}

// prebuildACPServer warms the build cache for the server the ACP client starts
// with `go run ./server`, keeping compile time outside the scenario budget.
func prebuildACPServer(t *testing.T, f fixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(t.TempDir(), "acp-server"), "./server")
	cmd.Dir = f.exampleDir(t, "acpserver/clientfiles")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("prebuild acpserver/clientfiles/server: %v\n%s", err, out)
	}
}
