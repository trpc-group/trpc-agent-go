//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package main demonstrates connecting to Gemini CLI through ACP.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"trpc.group/trpc-go/trpc-agent-go/agent/acpagent"
	"trpc.group/trpc-go/trpc-agent-go/examples/acpclient/internal/clienthelper"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

const appName = "gemini-acp-example"

var agentArgs = []string{
	"-y",
	"@google/gemini-cli",
	"--acp",
}

var (
	workDirPrefix = flag.String("work-dir-prefix", ".", "parent directory for ACP Scope workspaces")
	userID        = flag.String("user-id", "demo-user", "Framework user ID")
	sessionID     = flag.String("session-id", uuid.NewString(), "Framework session ID")
	extraArgs     clienthelper.StringListFlag
)

func init() {
	flag.Var(&extraArgs, "arg", "Additional ACP agent argument; repeat for multiple arguments")
}

func main() {
	flag.Parse()
	absoluteWorkDirPrefix, err := filepath.Abs(*workDirPrefix)
	if err != nil {
		log.Fatalf("resolve working directory prefix: %v", err)
	}
	args := append(append([]string(nil), agentArgs...), extraArgs...)

	acpAgent, err := acpagent.New(
		"gemini-acp",
		acpagent.WithDescription("Gemini CLI in ACP mode"),
		acpagent.WithCommand("npx"),
		acpagent.WithArgs(args...),
		acpagent.WithWorkDirPrefix(absoluteWorkDirPrefix),
		acpagent.WithStderrWriter(os.Stderr),
		acpagent.WithAuthMethodSelectorFunc(selectGeminiAuth),
	)
	if err != nil {
		log.Fatalf("create ACP agent: %v", err)
	}
	defer func() {
		if err := acpAgent.Close(); err != nil {
			log.Printf("close ACP agent: %v", err)
		}
	}()

	r := runner.NewRunner(appName, acpAgent)
	defer r.Close()

	ctx := context.Background()
	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("Gemini CLI ACP example. Type /close-session or /exit.")
	for {
		fmt.Print("You: ")
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				log.Printf("read input: %v", err)
			}
			return
		}
		prompt := strings.TrimSpace(scanner.Text())
		switch prompt {
		case "":
			continue
		case "/exit":
			return
		case "/close-session":
			if err := acpAgent.CloseSession(ctx, session.Key{
				AppName:   appName,
				UserID:    *userID,
				SessionID: *sessionID,
			}); err != nil {
				fmt.Printf("CloseSession failed: %v\n", err)
			} else {
				fmt.Println("ACP session closed.")
			}
			continue
		}
		if err := clienthelper.RunOnce(ctx, r, *userID, *sessionID, prompt); err != nil {
			fmt.Printf("Run failed: %v\n", err)
		}
	}
}

func selectGeminiAuth(
	_ context.Context,
	challenge acpagent.AuthChallenge,
) (acpagent.AuthSelection, error) {
	methodID := "gemini-api-key"
	if strings.EqualFold(
		strings.TrimSpace(os.Getenv("GOOGLE_GENAI_USE_VERTEXAI")),
		"true",
	) {
		methodID = "vertex-ai"
	}
	for _, method := range challenge.Methods {
		if method.ID == methodID && method.Type == acpagent.AuthMethodTypeAgent {
			return acpagent.AuthSelection{MethodID: method.ID}, nil
		}
	}
	return acpagent.AuthSelection{}, fmt.Errorf(
		"authentication method %q is not available",
		methodID,
	)
}
