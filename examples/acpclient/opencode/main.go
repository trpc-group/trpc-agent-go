//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package main demonstrates connecting to OpenCode through ACP.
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

const appName = "opencode-acp-example"

var (
	workDirPrefix = flag.String("work-dir-prefix", ".", "parent directory for ACP Scope workspaces")
	userID        = flag.String("user-id", "demo-user", "Framework user ID")
	sessionID     = flag.String("session-id", uuid.NewString(), "Framework session ID")
	printLogs     = flag.Bool("print-logs", false, "Write OpenCode ACP and server logs to stderr")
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
	var args []string
	if *printLogs {
		args = append(args, "--print-logs")
	}
	args = append(args, "acp")
	args = append(args, extraArgs...)

	acpAgent, err := acpagent.New(
		"opencode-acp",
		acpagent.WithDescription("OpenCode in ACP mode"),
		acpagent.WithCommand("opencode"),
		acpagent.WithArgs(args...),
		acpagent.WithWorkDirPrefix(absoluteWorkDirPrefix),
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
	key := session.Key{
		AppName:   appName,
		UserID:    *userID,
		SessionID: *sessionID,
	}
	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("OpenCode ACP example. Type /model, /close-session, or /exit.")
	for {
		fmt.Print("You: ")
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				log.Printf("read input: %v", err)
			}
			return
		}
		prompt := strings.TrimSpace(scanner.Text())
		if prompt == "" {
			continue
		}
		if handleModelCommand(ctx, acpAgent, key, prompt) {
			continue
		}
		switch prompt {
		case "/exit":
			return
		case "/close-session":
			if err := acpAgent.CloseSession(ctx, key); err != nil {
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

func handleModelCommand(
	ctx context.Context,
	acpAgent *acpagent.ACPAgent,
	key session.Key,
	prompt string,
) bool {
	if prompt != "/model" && !strings.HasPrefix(prompt, "/model ") {
		return false
	}

	selectOptions, ok := acpAgent.SessionConfigSelectOptions(key)
	if !ok {
		fmt.Println("ACP session is not active. Send a prompt first, then use /model.")
		return true
	}
	modelOption, ok := findModelConfigOption(selectOptions)
	if !ok {
		fmt.Println("The ACP agent did not advertise a model configuration option.")
		return true
	}

	requestedValue := strings.TrimSpace(strings.TrimPrefix(prompt, "/model"))
	if requestedValue == "" {
		fmt.Printf("Current model: %s\n", modelOption.CurrentValue)
		fmt.Println("Available models:")
		for _, value := range modelOption.Values {
			fmt.Printf("  %s\t%s\n", value.Value, value.Name)
		}
		return true
	}

	var selected *acpagent.SessionConfigSelectValue
	for index := range modelOption.Values {
		if modelOption.Values[index].Value == requestedValue {
			selected = &modelOption.Values[index]
			break
		}
	}
	if selected == nil {
		fmt.Printf("Unknown model %q. Available models:\n", requestedValue)
		for _, value := range modelOption.Values {
			fmt.Printf("  %s\t%s\n", value.Value, value.Name)
		}
		return true
	}

	if err := acpAgent.SetSessionConfigSelectOption(
		ctx,
		key,
		modelOption.ID,
		requestedValue,
	); err != nil {
		fmt.Printf("Switch model failed: %v\n", err)
		return true
	}
	fmt.Printf("Model set to %s (%s).\n", selected.Name, selected.Value)
	return true
}

func findModelConfigOption(
	options []acpagent.SessionConfigSelectOption,
) (acpagent.SessionConfigSelectOption, bool) {
	for _, option := range options {
		if option.Category == acpagent.SessionConfigOptionCategoryModel {
			return option, true
		}
	}
	return acpagent.SessionConfigSelectOption{}, false
}
