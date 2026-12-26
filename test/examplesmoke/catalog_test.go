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
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Inspect sources without resolving the dependencies of every nested Go module.
func TestCatalog(t *testing.T) {
	root := filepath.Join("..", "..", "examples")
	found := map[string][]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "vendor" || d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		if source.Name.Name != "main" {
			return nil
		}
		for _, decl := range source.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Recv == nil && fn.Name.Name == "main" {
				entry, err := filepath.Rel(root, filepath.Dir(path))
				if err != nil {
					return err
				}
				found[filepath.ToSlash(entry)] = nil
				break
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, s := range scenarios {
		if names[s.name] || s.name == "" || len(s.entries) == 0 {
			t.Fatalf("invalid scenario registration: %q", s.name)
		}
		names[s.name] = true
		for _, entry := range s.entries {
			if _, ok := found[entry]; !ok {
				t.Fatalf("%s: no main package in %s", s.name, entry)
			}
			found[entry] = append(found[entry], s.name)
		}
	}
	var entries []string
	registered := 0
	for entry, scenarios := range found {
		entries = append(entries, entry)
		if len(scenarios) > 0 {
			registered++
		}
	}
	if *inventory {
		slices.Sort(entries)
		for _, entry := range entries {
			status := strings.Join(found[entry], ",")
			if status == "" {
				status = "unregistered"
			}
			fmt.Printf("%s\t%s\n", entry, status)
		}
		fmt.Printf("discovered_entries=%d registered_entries=%d unregistered_entries=%d scenarios=%d\n", len(entries), registered, len(entries)-registered, len(names))
	}
}

func TestGroupFilter(t *testing.T) {
	if groups, err := parseGroupFilter(" "); err != nil || groups != nil {
		t.Fatalf("blank filter: got %v, %v", groups, err)
	}
	if groups, err := parseGroupFilter(" graph, protocol, graph "); err != nil || len(groups) != 2 || !groups["graph"] || !groups["protocol"] {
		t.Fatalf("multiple groups: got %v, %v", groups, err)
	}
	for _, raw := range []string{"unknown-group", "protocol,unknown-group"} {
		if _, err := parseGroupFilter(raw); err == nil || !strings.Contains(err.Error(), `"unknown-group"`) {
			t.Errorf("filter %q: expected error naming the unknown group, got %v", raw, err)
		}
	}
}

func TestChatSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quickeval.env")
	if err := os.WriteFile(path, []byte("export MODEL_NAME='chat'\nMODEL_NAME=embedding\nOPENAI_API_KEY='local-test'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := chatSettings(path, ""); err == nil || !strings.Contains(err.Error(), "duplicate MODEL_NAME") {
		t.Fatal("ambiguous chat model accepted")
	}
	got, err := chatSettings(path, "chat")
	if err != nil || got["MODEL_NAME"] != "chat" || got["OPENAI_API_KEY"] != "local-test" {
		t.Fatal("explicit chat override did not resolve duplicate model")
	}
	t.Setenv("MODEL_NAME", "")
	t.Setenv("OPENAI_API_KEY", "")
	if _, err := chatSettings("", ""); err == nil || !strings.Contains(err.Error(), "MODEL_NAME, OPENAI_API_KEY") {
		t.Fatal("missing config not reported")
	}
}

func TestRetryEvidence(t *testing.T) {
	const output = "== without_retry ==\nllm tool call: get_weather args={}\ntool attempt 1 for Shanghai\nresult: failed after 1 attempt(s): unexpected EOF\n== with_retry ==\nllm tool call: get_weather args={}\ntool attempt 1 for Shanghai\ntool attempt 2 for Shanghai\nresult: succeeded after 2 attempt(s)\ntool response: {\"attempt\":2,\"location\":\"Shanghai\",\"forecast\":\"sunny\"}\n"
	if err := checkRetry(output); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		strings.Replace(output, "tool attempt 2", "llm tool call: get_weather args={}\ntool attempt 2", 1),
		strings.Replace(output, "tool attempt 2 for Shanghai\n", "", 1),
		strings.Replace(output, "sunny", "", 1),
	} {
		if checkRetry(bad) == nil {
			t.Fatal("invalid retry evidence accepted")
		}
	}
}
