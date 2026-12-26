//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package main demonstrates how to use the OpenAI-compatible model with the
// MartLLM API (https://api.martllm.com/v1).
//
// MartLLM exposes an OpenAI-compatible Chat Completions API, so it works with
// the existing model/openai client by pointing the base URL at MartLLM and
// supplying a MartLLM API key. Models are addressed with the provider/model
// naming convention, e.g. "deepseek/deepseek-v4.1-flash".
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"
	"unicode/utf8"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// defaultMartLLMBaseURL is the OpenAI-compatible MartLLM endpoint.
const defaultMartLLMBaseURL = "https://api.martllm.com/v1"

func main() {
	// Read configuration from command line flags.
	modelName := flag.String("model", "deepseek/deepseek-v4.1-flash", "Name of the model to use (provider/model)")
	baseURL := flag.String("base-url", defaultMartLLMBaseURL, "MartLLM API base URL")
	flag.Parse()

	// MartLLM authenticates with a bearer key passed via MARTLLM_API_KEY.
	apiKey := os.Getenv("MARTLLM_API_KEY")
	if apiKey == "" {
		log.Fatal("MARTLLM_API_KEY is not set. Create a key at https://martllm.com/dashboard/keys")
	}

	fmt.Printf("🚀 Using configuration:\n")
	fmt.Printf("   📝 Model Name: %s\n", *modelName)
	fmt.Printf("   🌐 Base URL: %s\n", *baseURL)
	fmt.Printf("   🔑 API key sourced from MARTLLM_API_KEY\n")
	fmt.Println()

	// Create an OpenAI-compatible model instance pointed at MartLLM.
	// WithBaseURL and WithAPIKey are passed explicitly so the example works
	// without relying on OPENAI_BASE_URL / OPENAI_API_KEY.
	llm := openai.New(*modelName,
		openai.WithBaseURL(*baseURL),
		openai.WithAPIKey(apiKey),
	)

	failed := false

	fmt.Println("🔄 === Non-streaming Example ===")
	if err := runWithTimeout(llm, nonStreamingExample); err != nil {
		log.Printf("❌ Non-streaming example failed: %v", err)
		failed = true
	}

	fmt.Println("\n🌊 === Streaming Example ===")
	if err := runWithTimeout(llm, streamingExample); err != nil {
		log.Printf("❌ Streaming example failed: %v", err)
		failed = true
	}

	if failed {
		fmt.Println("⚠️ === Demo Failed ===")
		os.Exit(1)
	}
	fmt.Println("🎉 === Demo Complete ===")
}

// requestTimeout bounds each demonstration, so a request that never answers
// does not hang the example.
const requestTimeout = 2 * time.Minute

// runWithTimeout runs one demonstration with its own deadline. The OpenAI
// model drops its error when the context expires and just closes the
// response channel, so a demo can return nil after a timeout; report the
// deadline in that case instead of treating the demo as a success.
func runWithTimeout(llm *openai.Model, demo func(context.Context, *openai.Model) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	if err := demo(ctx, llm); err != nil {
		return err
	}
	return ctx.Err()
}

// nonStreamingExample demonstrates non-streaming usage against MartLLM.
func nonStreamingExample(ctx context.Context, llm *openai.Model) error {
	fmt.Println("💬 Sending non-streaming request...")

	temperature := 0.7
	maxTokens := 1000

	request := &model.Request{
		Messages: []model.Message{
			model.NewSystemMessage("You are a helpful assistant."),
			model.NewUserMessage("Tell me a short joke about programming."),
		},
		GenerationConfig: model.GenerationConfig{
			Temperature: &temperature,
			MaxTokens:   &maxTokens,
			Stream:      false,
		},
	}

	responseChan, err := llm.GenerateContent(ctx, request)
	if err != nil {
		return fmt.Errorf("failed to generate content: %w", err)
	}

	for response := range responseChan {
		if response.Error != nil {
			return fmt.Errorf("API error: %s", response.Error.Message)
		}

		if len(response.Choices) > 0 {
			choice := response.Choices[0]
			fmt.Printf("🤖 Response: %s\n", choice.Message.Content)

			if choice.FinishReason != nil {
				fmt.Printf("🏁 Finish reason: %s\n", *choice.FinishReason)
			}
		}

		if response.Usage != nil {
			fmt.Printf("💎 Token usage - Prompt: %d, Completion: %d, Total: %d\n",
				response.Usage.PromptTokens,
				response.Usage.CompletionTokens,
				response.Usage.TotalTokens)
		}

		if response.Done {
			break
		}
	}

	return nil
}

// streamingExample demonstrates streaming usage against MartLLM.
func streamingExample(ctx context.Context, llm *openai.Model) error {
	fmt.Println("🌊 Starting streaming request...")

	request := &model.Request{
		Messages: []model.Message{
			model.NewUserMessage("Write a short poem about AI."),
		},
		GenerationConfig: model.GenerationConfig{
			Stream: true,
		},
	}

	responseChan, err := llm.GenerateContent(ctx, request)
	if err != nil {
		return fmt.Errorf("failed to generate content: %w", err)
	}

	fmt.Print("📝 Streaming response: ")
	var fullContent string

	for response := range responseChan {
		if response.Error != nil {
			return fmt.Errorf("API error: %s", response.Error.Message)
		}

		if len(response.Choices) > 0 {
			choice := response.Choices[0]
			if choice.Delta.Content != "" {
				fmt.Print(choice.Delta.Content)
				fullContent += choice.Delta.Content
			}

			if choice.FinishReason != nil {
				fmt.Printf("\n🏁 Finish reason: %s\n", *choice.FinishReason)
			}
		}

		if response.Done {
			fmt.Printf("\n\n✅ Streaming completed. Full content length: %d characters\n", utf8.RuneCountInString(fullContent))
			break
		}
	}

	return nil
}
