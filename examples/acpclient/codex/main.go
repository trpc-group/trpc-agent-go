//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package main demonstrates connecting to Codex CLI through ACP.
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

const (
	appName         = "codex-acp-example"
	gatewayTokenEnv = "CODEX_GATEWAY_TOKEN"
)

var agentArgs = []string{
	"-y",
	"@agentclientprotocol/codex-acp",
}

var (
	workDirPrefix = flag.String("work-dir-prefix", ".", "parent directory for ACP Scope workspaces")
	userID        = flag.String("user-id", "demo-user", "Framework user ID")
	sessionID     = flag.String("session-id", uuid.NewString(), "Framework session ID")
	gatewayAuth   = flag.Bool("gateway-auth", false, "Enable gateway authentication with placeholder metadata; replace values before use")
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
		"codex-acp",
		acpagent.WithDescription("OpenAI Codex through the Codex ACP adapter"),
		acpagent.WithCommand("npx"),
		acpagent.WithArgs(args...),
		acpagent.WithWorkDirPrefix(absoluteWorkDirPrefix),
		acpagent.WithStderrWriter(os.Stderr),
		acpagent.WithAuthMethodSelectorFunc(newAuthMethodSelector(*gatewayAuth)),
		acpagent.WithMetaProviderFunc(newGatewayMetaProvider(*gatewayAuth)),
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
	fmt.Println("Codex ACP example. Type /close-session or /exit.")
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

func newAuthMethodSelector(useGateway bool) acpagent.AuthMethodSelectorFunc {
	return func(
		_ context.Context,
		challenge acpagent.AuthChallenge,
	) (acpagent.AuthSelection, error) {
		if useGateway {
			return selectAgentAuthMethod(challenge, "gateway")
		}
		if strings.TrimSpace(os.Getenv("CODEX_API_KEY")) != "" ||
			strings.TrimSpace(os.Getenv("OPENAI_API_KEY")) != "" {
			return selectAgentAuthMethod(challenge, "api-key")
		}
		return selectAgentAuthMethod(challenge, "chat-gpt")
	}
}

func selectAgentAuthMethod(
	challenge acpagent.AuthChallenge,
	methodID string,
) (acpagent.AuthSelection, error) {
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

func newGatewayMetaProvider(useGateway bool) acpagent.MetaProviderFunc {
	return func(
		_ context.Context,
		request acpagent.MetaRequest,
	) (map[string]any, error) {
		if !useGateway {
			return nil, nil
		}
		switch {
		case request.Operation == acpagent.MetaOperationInitialize &&
			request.Target == acpagent.MetaTargetAuthCapabilities:
			// Opt in through clientCapabilities.auth._meta, not initialize._meta.
			return map[string]any{"gateway": true}, nil
		case request.Operation == acpagent.MetaOperationAuthenticate &&
			request.Target == acpagent.MetaTargetRequest:
			token := strings.TrimSpace(os.Getenv(gatewayTokenEnv))
			if token == "" {
				return nil, fmt.Errorf(
					"%s is required when gateway authentication is enabled",
					gatewayTokenEnv,
				)
			}
			// These gateway fields are a codex-acp extension carried by ACP _meta.
			// Replace the placeholder URL and tenant with your gateway's values.
			return map[string]any{
				"gateway": map[string]any{
					"baseUrl":      "https://gateway.example.com/v1",
					"providerName": "Example gateway",
					"headers": map[string]string{
						"Authorization": "Bearer " + token,
						"X-Tenant-ID":   "example-tenant",
					},
				},
			}, nil
		default:
			return nil, nil
		}
	}
}
