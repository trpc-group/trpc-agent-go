//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package main demonstrates connecting to DeepSeek Harness through ACP.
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

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/acpagent"
	"trpc.group/trpc-go/trpc-agent-go/examples/acpclient/internal/clienthelper"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const appName = "dsh-acp-example"

var agentArgs = []string{"--profile", "acp"}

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
		"dsh-acp",
		acpagent.WithDescription("DeepSeek Harness in ACP mode"),
		acpagent.WithCommand("dsh"),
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
	fmt.Println("DSH ACP example. Type /model, /effort, /close-session, or /exit.")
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
		if handleSessionConfigCommand(
			ctx,
			acpAgent,
			key,
			prompt,
			"/model",
			acpagent.SessionConfigOptionCategoryModel,
		) {
			continue
		}
		if handleSessionConfigCommand(
			ctx,
			acpAgent,
			key,
			prompt,
			"/effort",
			acpagent.SessionConfigOptionCategoryThoughtLevel,
		) {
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
		if err := runOnce(ctx, r, *userID, *sessionID, prompt); err != nil {
			fmt.Printf("Run failed: %v\n", err)
		}
	}
}

func runOnce(
	ctx context.Context,
	r runner.Runner,
	userID string,
	sessionID string,
	prompt string,
) error {
	events, err := r.Run(
		ctx,
		userID,
		sessionID,
		model.NewUserMessage(prompt),
		agent.WithToolPermissionPolicyFunc(allowAllToolPermissions),
	)
	if err != nil {
		return err
	}
	for evt := range events {
		if evt == nil {
			continue
		}
		if evt.Error != nil {
			fmt.Printf("Error: %s (%s)\n", evt.Error.Message, evt.Error.Type)
			continue
		}
		clienthelper.PrintToolCall(evt)
		if evt.IsFinalResponse() && len(evt.Choices) > 0 {
			fmt.Printf("Assistant: %s\n", strings.TrimSpace(evt.Choices[0].Message.Content))
		}
	}
	return nil
}

func allowAllToolPermissions(
	_ context.Context,
	_ *tool.PermissionRequest,
) (tool.PermissionDecision, error) {
	return tool.AllowPermission(), nil
}

func handleSessionConfigCommand(
	ctx context.Context,
	acpAgent *acpagent.ACPAgent,
	key session.Key,
	prompt string,
	command string,
	category acpagent.SessionConfigOptionCategory,
) bool {
	if prompt != command && !strings.HasPrefix(prompt, command+" ") {
		return false
	}

	options, ok := acpAgent.SessionConfigSelectOptions(key)
	if !ok {
		fmt.Println("ACP session is not active. Send a prompt first.")
		return true
	}
	option, ok := findSessionConfigOption(options, category)
	if !ok {
		fmt.Printf("The ACP agent did not advertise a %s option.\n", category)
		return true
	}

	requestedValue := strings.TrimSpace(strings.TrimPrefix(prompt, command))
	if requestedValue == "" {
		fmt.Printf("Current %s: %s\n", option.Name, option.CurrentValue)
		fmt.Println("Available values:")
		for _, value := range option.Values {
			fmt.Printf("  %s\t%s\n", value.Value, value.Name)
		}
		return true
	}

	var selected *acpagent.SessionConfigSelectValue
	for index := range option.Values {
		if option.Values[index].Value == requestedValue {
			selected = &option.Values[index]
			break
		}
	}
	if selected == nil {
		fmt.Printf("Unknown value %q. Available values:\n", requestedValue)
		for _, value := range option.Values {
			fmt.Printf("  %s\t%s\n", value.Value, value.Name)
		}
		return true
	}

	if err := acpAgent.SetSessionConfigSelectOption(
		ctx,
		key,
		option.ID,
		requestedValue,
	); err != nil {
		fmt.Printf("Update %s failed: %v\n", option.Name, err)
		return true
	}
	fmt.Printf("%s set to %s (%s).\n", option.Name, selected.Name, selected.Value)
	return true
}

func findSessionConfigOption(
	options []acpagent.SessionConfigSelectOption,
	category acpagent.SessionConfigOptionCategory,
) (acpagent.SessionConfigSelectOption, bool) {
	for _, option := range options {
		if option.Category == category {
			return option, true
		}
	}
	return acpagent.SessionConfigSelectOption{}, false
}
