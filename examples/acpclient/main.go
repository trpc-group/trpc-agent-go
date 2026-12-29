//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package main demonstrates sharing one ACP agent across users and sessions.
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
	"sync"

	"github.com/google/uuid"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/acpagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	appName   = "acp-client-example"
	agentName = "acp-client"
)

type repeatedArgs []string

func (a *repeatedArgs) String() string { return strings.Join(*a, " ") }

func (a *repeatedArgs) Set(value string) error {
	*a = append(*a, value)
	return nil
}

func main() {
	command := flag.String("command", "dsh", "ACP agent executable; setting this replaces the default DSH launch")
	workDirPrefix := flag.String("work-dir-prefix", ".", "parent directory for ACP Scope workspaces")
	userID := flag.String("user-id", "demo-user", "Framework user ID")
	sessionID := flag.String("session-id", uuid.NewString(), "Framework session ID")
	var args repeatedArgs
	flag.Var(&args, "arg", "Agent argument; appended to --profile acp when -command is omitted; may be repeated")
	flag.Parse()
	useDefaultCommand := true
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "command" {
			useDefaultCommand = false
		}
	})
	if useDefaultCommand {
		args = append([]string{"--profile", "acp"}, args...)
	}
	prefix, err := filepath.Abs(*workDirPrefix)
	if err != nil {
		log.Fatalf("resolve working directory prefix: %v", err)
	}
	current := session.Key{AppName: appName, UserID: *userID, SessionID: *sessionID}
	if err := current.CheckSessionKey(); err != nil {
		log.Fatalf("invalid initial session: %v", err)
	}

	// DSH reads model credentials and gateway settings from its ACP profile.
	acpAgent, err := acpagent.New(
		agentName,
		acpagent.WithCommand(*command),
		acpagent.WithArgs(args...),
		acpagent.WithWorkDirPrefix(prefix),
		acpagent.WithStderrWriter(os.Stderr),
		acpagent.WithAuthMethodSelectorFunc(selectAgentAuth),
	)
	if err != nil {
		log.Fatalf("create ACP agent: %v", err)
	}
	// One agent, runner, and session service are shared by every user/session.
	service := inmemory.NewSessionService()
	r := runner.NewRunner(appName, acpAgent, runner.WithSessionService(service))
	ctx, cancel := context.WithCancel(context.Background())
	var pending sync.WaitGroup
	defer func() {
		cancel()
		if err := acpAgent.Close(); err != nil {
			log.Printf("close ACP agent: %v", err)
		}
		pending.Wait()
		if err := r.Close(); err != nil {
			log.Printf("close runner: %v", err)
		}
		if err := service.Close(); err != nil {
			log.Printf("close session service: %v", err)
		}
	}()
	var outputMu sync.Mutex
	printf := func(format string, values ...any) {
		outputMu.Lock()
		defer outputMu.Unlock()
		fmt.Printf(format, values...)
	}
	printf("Type a prompt or /help. All users share one ACPAgent and Runner.\n")
	showWorkspace(ctx, service, current, sessionLabel(current), printf)
	scanner := bufio.NewScanner(os.Stdin)
	runID := 0
	for {
		printf("You [%s]: ", sessionLabel(current))
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				log.Printf("read input: %v", err)
			}
			return
		}
		input := strings.TrimSpace(scanner.Text())
		if input == "" {
			continue
		}
		fields := strings.Fields(input)
		switch fields[0] {
		case "/user", "/session":
			if len(fields) != 2 {
				printf("Usage: %s <id>\n", fields[0])
				continue
			}
			key := current
			if fields[0] == "/user" {
				key.UserID = fields[1]
			} else {
				key.SessionID = fields[1]
			}
			if err := key.CheckSessionKey(); err != nil {
				printf("Invalid session: %v\n", err)
				continue
			}
			current = key
			showWorkspace(ctx, service, current, sessionLabel(current), printf)
			continue
		case "/new", "/whoami", "/wait", "/close-session", "/help", "/exit":
			if len(fields) != 1 {
				printf("Usage: %s\n", fields[0])
				continue
			}
			switch fields[0] {
			case "/new":
				current.SessionID = uuid.NewString()
				showWorkspace(ctx, service, current, sessionLabel(current), printf)
			case "/whoami":
				showWorkspace(ctx, service, current, sessionLabel(current), printf)
			case "/wait":
				pending.Wait()
				printf("All background event streams ended.\n")
			case "/close-session":
				if err := acpAgent.CloseSession(ctx, current); err != nil {
					printf("[%s] CloseSession failed: %v\n", sessionLabel(current), err)
				} else {
					printf("[%s] ACP session closed; identity is retained. Use /new for a fresh session.\n", sessionLabel(current))
				}
			case "/help":
				printf("/user <id>, /session <id>, /new, /whoami, /async <text>, /wait, /close-session, /exit\n")
			case "/exit":
				return
			}
			continue
		}
		background := fields[0] == "/async"
		if background {
			input = strings.TrimSpace(strings.TrimPrefix(input, "/async"))
			if input == "" {
				printf("Usage: /async <text>\n")
				continue
			}
		}
		// Snapshot the target and prompt before the next input can switch users.
		key, prompt := current, input
		runID++
		label := fmt.Sprintf("run=%d %s", runID, sessionLabel(key))
		printf("[%s] Started prompt.\n", label)
		run := func() { runPrompt(ctx, r, service, key, label, prompt, printf) }
		if background {
			pending.Add(1)
			go func() {
				defer pending.Done()
				run()
			}()
		} else {
			run()
		}
	}
}

func runPrompt(ctx context.Context, r runner.Runner, service session.Service, key session.Key,
	label, prompt string, printf func(string, ...any)) {
	events, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage(prompt),
		agent.WithToolPermissionPolicyFunc(func(context.Context, *tool.PermissionRequest) (tool.PermissionDecision, error) {
			return tool.AllowPermission(), nil
		}))
	if err != nil {
		printError(label, model.ResponseErrorFromError(err, "agent_run_error"), printf)
		return
	}
	for evt := range events {
		if evt == nil {
			continue
		}
		if evt.Error != nil {
			printError(label, evt.Error, printf)
			continue
		}
		if evt.IsToolCallResponse() && len(evt.Choices) > 0 {
			for _, call := range evt.Choices[0].Message.ToolCalls {
				printf("[%s] Tool call: %s %s\n", label, call.Function.Name, strings.TrimSpace(string(call.Function.Arguments)))
			}
		}
		if evt.IsFinalResponse() && len(evt.Choices) > 0 {
			printf("[%s] Assistant: %s\n", label, strings.TrimSpace(evt.Choices[0].Message.Content))
		}
	}
	showWorkspace(ctx, service, key, label, printf)
	printf("[%s] Event stream ended.\n", label)
}

func showWorkspace(ctx context.Context, service session.Service, key session.Key, label string,
	printf func(string, ...any)) {
	sess, err := service.GetSession(ctx, key)
	if err != nil {
		printf("[%s] Read workspace failed: %v\n", label, err)
		return
	}
	// Display the framework's persisted workspace rather than resolving it again.
	var workDir []byte
	if sess != nil {
		workDir, _ = sess.GetState("agent.acp." + agentName + ".workspace_work_dir")
	}
	if len(workDir) == 0 {
		printf("[%s] Workspace: not bound yet; send a prompt first.\n", label)
		return
	}
	printf("[%s] Workspace: %s\n", label, workDir)
}

func printError(label string, err *model.ResponseError, printf func(string, ...any)) {
	code := ""
	if err.Code != nil {
		code = " code=" + *err.Code
	}
	printf("[%s] Error: %s (type=%s%s)\n", label, err.Message, err.Type, code)
}

func sessionLabel(key session.Key) string {
	return fmt.Sprintf("user=%q session=%q", key.UserID, key.SessionID)
}

func selectAgentAuth(_ context.Context, challenge acpagent.AuthChallenge) (acpagent.AuthSelection, error) {
	for _, method := range challenge.Methods {
		if method.Type == acpagent.AuthMethodTypeAgent {
			return acpagent.AuthSelection{MethodID: method.ID}, nil
		}
	}
	return acpagent.AuthSelection{}, errors.New("no agent authentication method is available")
}
