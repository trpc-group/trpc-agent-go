//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package floo

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/codeexecutor"
)

// fakeFloo serves the subset of the Floo sandbox wire protocol the
// executor uses: app, image, create, run, and terminate.
type fakeFloo struct {
	t         *testing.T
	lastRun   map[string]any
	terminate bool
}

func (f *fakeFloo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
		f.t.Errorf("Authorization header = %q, want Bearer test-key", got)
	}
	if got := r.Header.Get("Floo-Sandbox-Wire"); got != wireVersion {
		f.t.Errorf("Floo-Sandbox-Wire header = %q, want %q", got, wireVersion)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Fatalf("read request body: %v", err)
	}
	line, _, _ := strings.Cut(string(body), "\n")
	var args map[string]any
	if err := json.Unmarshal([]byte(line), &args); err != nil {
		f.t.Fatalf("decode request for %s: %v", r.URL.Path, err)
	}

	answer := func(fields map[string]any, payload string) {
		head, err := json.Marshal(fields)
		if err != nil {
			f.t.Fatalf("encode answer: %v", err)
		}
		_, _ = w.Write(head)
		_, _ = w.Write([]byte("\n" + payload))
	}

	switch strings.TrimPrefix(r.URL.Path, "/v1/sandbox/") {
	case "app":
		answer(map[string]any{"app_id": "app-1"}, "")
	case "image":
		answer(map[string]any{"built": true}, "")
	case "create":
		answer(map[string]any{"sandbox_id": "sb-1"}, "")
	case "run":
		f.lastRun = args
		// One stdout chunk ("hello\n", 6 bytes) and one stderr chunk
		// ("warn\n", 5 bytes), ended in the same answer.
		answer(map[string]any{
			"process_id": "p-1",
			"chunks":     []any{[]any{1, 6}, []any{2, 5}},
			"ended":      true,
			"returncode": float64(0),
		}, "hello\nwarn\n")
	case "terminate":
		f.terminate = true
		answer(map[string]any{"exit_code": float64(0)}, "")
	default:
		f.t.Errorf("unexpected call path %s", r.URL.Path)
		http.NotFound(w, r)
	}
}

func TestExecuteCodeAgainstFakeFloo(t *testing.T) {
	fake := &fakeFloo{t: t}
	server := httptest.NewServer(fake)
	defer server.Close()

	executor, err := New(
		WithAPIKey("test-key"),
		WithAPIURL(server.URL),
		WithHTTPClient(server.Client()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := executor.SandboxID(); got != "sb-1" {
		t.Fatalf("SandboxID = %q, want sb-1", got)
	}

	result, err := executor.ExecuteCode(context.Background(),
		codeexecutor.CodeExecutionInput{
			CodeBlocks: []codeexecutor.CodeBlock{
				{Language: "python", Code: "print('hello')"},
			},
		})
	if err != nil {
		t.Fatalf("ExecuteCode: %v", err)
	}
	if want := "hello\n[stderr] warn\n"; result.Output != want {
		t.Fatalf("Output = %q, want %q", result.Output, want)
	}
	runArgs, _ := fake.lastRun["args"].([]any)
	if len(runArgs) != 3 || runArgs[0] != "python3" || runArgs[1] != "-c" {
		t.Fatalf("run args = %v, want a python3 -c invocation", fake.lastRun["args"])
	}

	if err := executor.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !fake.terminate {
		t.Fatal("Close did not terminate the owned sandbox")
	}
	if got := executor.SandboxID(); got != "" {
		t.Fatalf("SandboxID after Close = %q, want empty", got)
	}
}

func TestNewRequiresAPIKey(t *testing.T) {
	t.Setenv("FLOO_KEY", "")
	t.Setenv("FLOO_API_KEY", "")
	if _, err := New(); err == nil {
		t.Fatal("New without an API key succeeded, want an error")
	}
}

func TestCommandFor(t *testing.T) {
	for language, want := range map[string]string{
		"":       "python3",
		"python": "python3",
		"bash":   "/bin/bash",
	} {
		args, err := commandFor(codeexecutor.CodeBlock{Language: language, Code: "x"})
		if err != nil {
			t.Fatalf("commandFor(%q): %v", language, err)
		}
		if args[0] != want {
			t.Fatalf("commandFor(%q) = %v, want program %q", language, args, want)
		}
	}
	if _, err := commandFor(codeexecutor.CodeBlock{Language: "ruby", Code: "x"}); err == nil {
		t.Fatal("commandFor(ruby) succeeded, want an unsupported language error")
	}
}
