//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package main demonstrates connecting to CodeBuddy Code through ACP.
package main

import (
	"bufio"
	"context"
	"errors"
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

const appName = "codebuddy-acp-example"

var agentArgs = []string{"--acp"}

var (
	workDirPrefix = flag.String("work-dir-prefix", ".", "parent directory for ACP Scope workspaces")
	userID        = flag.String("user-id", "demo-user", "Framework user ID")
	sessionID     = flag.String("session-id", uuid.NewString(), "Framework session ID")
	authMethod    = flag.String(
		"auth-method",
		"",
		"CodeBuddy ACP auth method ID; empty selects from CODEBUDDY_INTERNET_ENVIRONMENT",
	)
	extraArgs clienthelper.StringListFlag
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
		"codebuddy-acp",
		acpagent.WithDescription("CodeBuddy Code in ACP mode"),
		acpagent.WithCommand("codebuddy"),
		acpagent.WithArgs(args...),
		acpagent.WithWorkDirPrefix(absoluteWorkDirPrefix),
		acpagent.WithStderrWriter(os.Stderr),
		acpagent.WithAuthMethodSelectorFunc(newAuthMethodSelector(*authMethod)),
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
	fmt.Println("CodeBuddy ACP example. Type /exit to quit.")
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
		}
		if err := clienthelper.RunOnce(ctx, r, *userID, *sessionID, prompt); err != nil {
			fmt.Printf("Run failed: %v\n", err)
		}
	}
}

func newAuthMethodSelector(override string) acpagent.AuthMethodSelectorFunc {
	methodID := strings.TrimSpace(override)
	var inferenceErr error
	if methodID == "" {
		methodID, inferenceErr = authMethodFromEnvironment()
	}
	return func(
		_ context.Context,
		challenge acpagent.AuthChallenge,
	) (acpagent.AuthSelection, error) {
		if inferenceErr != nil {
			return acpagent.AuthSelection{}, inferenceErr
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
}

func authMethodFromEnvironment() (string, error) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CODEBUDDY_INTERNET_ENVIRONMENT"))) {
	case "", "external":
		return "external", nil
	case "internal":
		return "internal", nil
	case "selfhosted":
		return "selfhosted", nil
	default:
		return "", errors.New(
			"no default authentication method for this CodeBuddy deployment; set -auth-method",
		)
	}
}
