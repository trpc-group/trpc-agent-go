//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package main demonstrates connecting to the Pi coding agent through ACP.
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
)

const appName = "pi-acp-example"

var agentArgs = []string{
	"-y",
	"pi-acp",
}

var (
	workDir     = flag.String("work-dir", ".", "ACP agent working directory")
	userID      = flag.String("user-id", "demo-user", "Framework user ID")
	sessionID   = flag.String("session-id", uuid.NewString(), "Framework session ID")
	idleTimeout = flag.Duration("idle-timeout", 0, "ACP process idle timeout; zero disables")
	extraArgs   clienthelper.StringListFlag
)

func init() {
	flag.Var(&extraArgs, "arg", "Additional ACP agent argument; repeat for multiple arguments")
}

func main() {
	flag.Parse()
	absoluteWorkDir, err := filepath.Abs(*workDir)
	if err != nil {
		log.Fatalf("resolve working directory: %v", err)
	}
	args := append(append([]string(nil), agentArgs...), extraArgs...)

	acpAgent, err := acpagent.New(
		"pi-acp",
		acpagent.WithDescription("Pi coding agent through the pi-acp adapter"),
		acpagent.WithCommand("npx"),
		acpagent.WithArgs(args...),
		acpagent.WithWorkDir(absoluteWorkDir),
		acpagent.WithIdleTimeout(*idleTimeout),
		acpagent.WithStderrWriter(os.Stderr),
		acpagent.WithAuthMethodSelectorFunc(clienthelper.SelectAgentAuth),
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
	fmt.Println("Pi ACP example. Type /exit to quit.")
	for {
		fmt.Print("You: ")
		if !scanner.Scan() {
			return
		}
		prompt := strings.TrimSpace(scanner.Text())
		switch prompt {
		case "":
			continue
		case "/exit":
			return
		}
		if err := clienthelper.RunOnce(ctx, r, *userID, *sessionID, prompt); err != nil {
			fmt.Printf("Run failed: %v\n", err)
		}
	}
}
