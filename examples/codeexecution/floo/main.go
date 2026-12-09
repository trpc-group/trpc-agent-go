//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package main demonstrates how to use the Floo Sandbox code execution
// capabilities with LLMAgent.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/codeexecutor/floo"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

func main() {
	// Read configuration from command line flags.
	modelName := flag.String("model", "deepseek-v4-flash", "Name of the model to use")
	flag.Parse()

	fmt.Printf("Creating LLMAgent with Floo Sandbox code executor:\n")
	fmt.Printf("- Model Name: %s\n", *modelName)
	fmt.Printf("- Code Executor: Floo Sandbox\n")
	fmt.Printf("- Floo executor will read FLOO_KEY from environment\n")
	fmt.Printf("- OpenAI SDK will automatically read OPENAI_API_KEY and OPENAI_BASE_URL from environment\n")
	fmt.Println()

	// Create a model instance.
	// The OpenAI SDK will automatically read OPENAI_API_KEY and OPENAI_BASE_URL from environment variables.
	modelInstance := openai.New(*modelName)

	// Create generation config.
	genConfig := model.GenerationConfig{
		MaxTokens:   intPtr(1000),
		Temperature: floatPtr(0.7),
		Stream:      true,
	}

	// Create a Floo Sandbox code executor.
	// This creates a sandbox in the default Floo app, building the default
	// Debian + Python 3.12 image first when needed. Make sure FLOO_KEY is
	// set to a Floo API key; the first run may take a while because the
	// image build happens on Floo's side.
	flooExecutor, err := floo.New()
	if err != nil {
		log.Fatalf("Failed to create Floo executor: %v", err)
	}
	defer func() {
		if cerr := flooExecutor.Close(); cerr != nil {
			log.Printf("Failed to close Floo executor: %v", cerr)
		}
	}()

	// Alternative configurations:
	//
	// 1) Use a custom Dockerfile for the sandbox image:
	// flooExecutor, err := floo.New(
	//     floo.WithDockerfile("FROM python:3.11-slim\nRUN pip install numpy\n"),
	// )
	//
	// 2) Connect to an existing sandbox instead of creating one (Close
	// then leaves it running):
	// flooExecutor, err := floo.New(
	//     floo.WithSandboxID("sb-..."),
	// )
	//
	// 3) Inject environment variables into the sandbox:
	// flooExecutor, err := floo.New(
	//     floo.WithEnvVars(map[string]string{"APP_ENV": "prod"}),
	// )

	name := "floo_data_agent"
	// Create an LLMAgent with the Floo Sandbox code executor.
	llmAgent := llmagent.New(
		name,
		llmagent.WithModel(modelInstance),
		llmagent.WithDescription("agent for data science tasks running in a Floo Sandbox"),
		llmagent.WithInstruction(`You are a data assistant. Your code is executed inside an isolated Floo Sandbox.

When computation is needed, reply with exactly one runnable fenced `+"`python`"+` code block and no surrounding prose, explanations, or additional text. The framework will auto-execute this block via WithCodeExecutor.
Summarize the code execution result in your final answer, including all pieces of data relevant to the user query.
You should NEVER install any package on your own like pip install ....
`),
		llmagent.WithGenerationConfig(genConfig),
		llmagent.WithCodeExecutor(flooExecutor),
	)

	r := runner.NewRunner(
		"floo_data_agent",
		llmAgent,
	)
	defer r.Close()

	eventChan, err := r.Run(context.Background(), "user-id", "session-id", model.NewUserMessage("analyze some sample data: 5, 12, 8, 15, 7, 9, 11"))
	if err != nil {
		log.Fatalf("Failed to run LLMAgent: %v", err)
	}

	fmt.Println("\n=== LLMAgent Execution ===")
	fmt.Println("Processing events from LLMAgent:")

	eventCount := 0
	for event := range eventChan {
		eventCount++

		fmt.Printf("\n--- Event %d ---\n", eventCount)
		fmt.Printf("ID: %s\n", event.ID)
		fmt.Printf("Author: %s\n", event.Author)
		fmt.Printf("InvocationID: %s\n", event.InvocationID)
		fmt.Printf("Object: %s\n", event.Object)

		if event.Error != nil {
			fmt.Printf("Error: %s (Type: %s)\n", event.Error.Message, event.Error.Type)
		}

		if len(event.Response.Choices) > 0 {
			choice := event.Response.Choices[0]
			if choice.Message.Content != "" {
				fmt.Printf("Message Content: %s\n", choice.Message.Content)
			}
			if choice.Delta.Content != "" {
				fmt.Printf("Delta Content: %s\n", choice.Delta.Content)
			}
			if choice.FinishReason != nil {
				fmt.Printf("Finish Reason: %s\n", *choice.FinishReason)
			}
		}

		if event.Usage != nil {
			fmt.Printf("Token Usage - Prompt: %d, Completion: %d, Total: %d\n",
				event.Usage.PromptTokens,
				event.Usage.CompletionTokens,
				event.Usage.TotalTokens)
		}

		fmt.Printf("Done: %t\n", event.Done)
		if event.Done {
			break
		}
	}

	fmt.Printf("\n=== Execution Complete ===\n")
	fmt.Printf("Total events processed: %d\n", eventCount)
	fmt.Println("=== Demo Complete ===")
}

// intPtr returns a pointer to the given int value.
func intPtr(i int) *int {
	return &i
}

// floatPtr returns a pointer to the given float64 value.
func floatPtr(f float64) *float64 {
	return &f
}
